package httpcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

func deferredTestBody(t *testing.T, ctx context.Context, dir string, data []byte) *PendingBody {
	t.Helper()
	d, err := NewResponseStage(ctx, dir, StageKind("verify-unknown"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.DeferSHA256()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err = d.Write([]byte{1}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("old writer: %v", err)
	}
	if _, err = d.Seal(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("old seal: %v", err)
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Write(data); err != nil {
		t.Fatal(err)
	}
	p, err := s.Seal()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func deferredTestStage(t *testing.T, ctx context.Context, dir string, data []byte) (*PendingBody, io.ReadCloser) {
	t.Helper()
	p := deferredTestBody(t, ctx, dir, data)
	r, err := p.OpenReader()
	if err != nil {
		t.Fatal(err)
	}
	return p, r
}

func TestDeferredResponseIndependentSourceAndDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		corrupt, replace, drain, empty, cache bool
	}{
		{name: "valid", cache: true}, {name: "empty", empty: true, cache: true}, {name: "corrupt-file", corrupt: true},
		{name: "ignored-reader", replace: true}, {name: "equal-length-change", replace: true, drain: true},
		{name: "restore-original-after-file-corruption", corrupt: true, replace: true, drain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, budget, dir := directHandlerCache(t, 1<<20)
			data := []byte("original mirror representation")
			if tc.empty {
				data = nil
			}
			proxy := &httputil.ReverseProxy{
				Rewrite: func(*httputil.ProxyRequest) {},
				Transport: verifiedStageTransport(func(req *http.Request) (*http.Response, error) {
					p, r := deferredTestStage(t, req.Context(), dir, data)
					res := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: r, ContentLength: int64(len(data)), Request: req}
					res.Header.Set("Content-Length", strconv.Itoa(len(data)))
					res.Header.Set("Cache-Control", "max-age=3600")
					if !OfferPendingResponseStage(req.Context(), res, p) {
						t.Fatal("offer refused")
					}
					if _, err := p.OpenReader(); err == nil {
						t.Fatal("second pending reader")
					}
					if tc.corrupt {
						fd, e := os.OpenFile(p.ref.data.path, os.O_WRONLY, 0)
						if e != nil {
							t.Fatal(e)
						}
						_, e = fd.WriteAt([]byte("!"), int64(len(data)-1))
						if e != nil {
							t.Fatal(e)
						}
						if e = fd.Close(); e != nil {
							t.Fatal(e)
						}
					}
					return res, nil
				}),
				ModifyResponse: func(res *http.Response) error {
					if tc.replace {
						if tc.drain {
							_, _ = io.Copy(io.Discard, res.Body)
						}
						_ = res.Body.Close()
						altered := bytes.Clone(data)
						if tc.drain && !tc.corrupt {
							altered[0] ^= 1
						}
						res.Body = io.NopCloser(bytes.NewReader(altered))
					}
					SelectResponseStage(res.Request.Context(), res)
					return nil
				},
			}
			h := NewHandlerWithOptions(c, proxy, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
			req := httptest.NewRequest("GET", "http://mirror.test/item", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			h.writes.Wait()
			if rec.Code != 200 {
				t.Fatalf("status %d", rec.Code)
			}
			checkDirectHandlerEntry(t, c, req, tc.cache, string(data))
			budget.assertReleased(t)
		})
	}
}

func TestDeferredScratchRefusalPreservesUnconsumedStage(t *testing.T) {
	c, b, dir := directHandlerCache(t, 127)
	slot := &responseStageSlot{provider: c.(DirectStageProvider), budget: b}
	ctx := context.WithValue(t.Context(), responseStageKey{}, slot)
	d, err := NewResponseStage(ctx, dir, "verify")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.DeferSHA256(); !errors.Is(err, ErrDirectStageUnavailable) {
		t.Fatalf("expected optional fallback, got %v", err)
	}
	if _, err = d.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	s, err := d.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if s.SHA256() != sha256.Sum256([]byte("ok")) {
		t.Fatal("original stage changed")
	}
	_ = s.Close()
	b.assertReleased(t)
}

type gatedFileSHA struct {
	hash.Hash
	progress        int
	pause, advanced chan struct{}
}

func (h *gatedFileSHA) Write(b []byte) (int, error) {
	h.progress++
	if h.progress == 3 {
		<-h.pause
	}
	n, e := h.Hash.Write(b)
	if h.progress == 3 {
		close(h.advanced)
	}
	return n, e
}

type gatedClientWriter struct {
	http.ResponseWriter
	writes  int
	blocked chan struct{}
	resume  chan struct{}
}

func (w *gatedClientWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		close(w.blocked)
		<-w.resume
	}
	n, e := w.ResponseWriter.Write(p)
	if w.writes == 1 {
		w.ResponseWriter.(http.Flusher).Flush()
	}
	return n, e
}

func TestDeferredFileSHAAdvancesDuringBlockedClientWrite(t *testing.T) {
	c, budget, dir := directHandlerCache(t, 2<<20)
	data := bytes.Repeat([]byte("12345678"), 32<<10)
	pause, advanced := make(chan struct{}), make(chan struct{})
	blocked, resume := make(chan struct{}), make(chan struct{})
	unpause := sync.OnceFunc(func() { close(pause) })
	unblock := sync.OnceFunc(func() { close(resume) })
	proxy := &httputil.ReverseProxy{Rewrite: func(*httputil.ProxyRequest) {},
		Transport: verifiedStageTransport(func(req *http.Request) (*http.Response, error) {
			p, r := deferredTestStage(t, req.Context(), dir, data)
			p.delivery.fileSHA = &gatedFileSHA{Hash: sha256.New(), pause: pause, advanced: advanced}
			res := &http.Response{StatusCode: 200, Header: make(http.Header), Body: r, ContentLength: int64(len(data)), Request: req}
			res.Header.Set("Cache-Control", "max-age=3600")
			res.Header.Set("Content-Length", strconv.Itoa(len(data)))
			if !OfferPendingResponseStage(req.Context(), res, p) {
				t.Error("pending offer refused")
			}
			return res, nil
		}), ModifyResponse: func(res *http.Response) error { SelectResponseStage(res.Request.Context(), res); return nil },
	}
	h := NewHandlerWithOptions(c, proxy, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
	returned := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		h.ServeHTTP(&gatedClientWriter{ResponseWriter: w, blocked: blocked, resume: resume}, r)
	}))
	defer srv.Close()
	defer unblock()
	defer unpause()
	client := srv.Client()
	client.Timeout = 5 * time.Second
	res, err := client.Get(srv.URL + "/item")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	var first [1]byte
	if _, err = io.ReadFull(res.Body, first[:]); err != nil || first[0] != data[0] {
		t.Fatalf("first byte %x, %v", first, err)
	}
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("subsequent downstream write did not block")
	}
	req := httptest.NewRequest("GET", "/item", nil)
	checkDirectHandlerEntry(t, c, req, false, "")
	unpause()
	select {
	case <-advanced:
	case <-time.After(5 * time.Second):
		t.Fatal("file SHA did not advance while downstream Write was blocked")
	}
	unblock()
	rest, err := io.ReadAll(res.Body)
	if err != nil || !bytes.Equal(rest, data[1:]) {
		t.Fatal("incomplete response", err)
	}
	<-returned
	h.writes.Wait()
	checkDirectHandlerEntry(t, c, req, true, string(data))
	budget.assertReleased(t)
}

type deferredFaultWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	short  bool
}

func (w *deferredFaultWriter) Write(p []byte) (int, error) {
	if w.cancel != nil {
		w.cancel()
	}
	if w.short && len(p) > 0 {
		return w.ResponseRecorder.Write(p[:len(p)-1])
	}
	return w.ResponseRecorder.Write(p)
}

func TestDeferredImplicitHeadersAndFinalWrite(t *testing.T) {
	for _, fault := range []string{"none", "cancel", "short", "file-changed-after-read"} {
		t.Run(fault, func(t *testing.T) {
			c, budget, dir := directHandlerCache(t, 2<<20)
			data := bytes.Repeat([]byte{121}, 256<<10)
			pool := &deferredTestPool{t: t, buf: make([]byte, 128<<10)}
			up := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				p := deferredTestBody(t, req.Context(), dir, data)
				b, err := p.OpenReaderWithBufferPool(pool)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() {
					if err := b.Close(); err != nil {
						t.Error(err)
					}
				}()
				res := &http.Response{StatusCode: 200, Body: b}
				if !OfferPendingResponseStage(req.Context(), res, p) {
					t.Error("offer refused")
					return
				}
				SelectResponseStage(req.Context(), res)
				w.Header().Set("Cache-Control", "max-age=3600")
				_, err = io.Copy(w, b)
				if fault != "short" && err != nil {
					t.Error(err)
				}
				if fault == "file-changed-after-read" {
					// All evidence has been observed, but the cache still has not
					// acquired ownership. Model an equal-length file modification.
					fd, e := os.OpenFile(p.ref.data.path, os.O_WRONLY, 0)
					if e != nil {
						t.Error(e)
						return
					}
					_, e = fd.WriteAt([]byte{42}, 0)
					if e != nil {
						t.Error(e)
					}
					_ = fd.Close()
					later := p.ref.data.identity.ModTime().Add(time.Second)
					if e = os.Chtimes(p.ref.data.path, later, later); e != nil {
						t.Error(e)
					}
				}
				if fault == "none" && p.delivery.pipe == nil {
					t.Error("delivery before implicit headers disabled subsequent overlap")
				}
			})
			h := NewHandlerWithOptions(c, up, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, "GET", "http://mirror.test/item", nil)
			w := &deferredFaultWriter{ResponseRecorder: httptest.NewRecorder(), short: fault == "short"}
			if fault == "cancel" {
				w.cancel = cancel
			}
			h.ServeHTTP(w, req)
			h.writes.Wait()
			checkDirectHandlerEntry(t, c, req, fault == "none", string(data))
			if fault == "cancel" && (pool.gets != 1 || pool.puts != 1) {
				t.Errorf("canceled request pool counts get=%d put=%d", pool.gets, pool.puts)
			}
			budget.assertReleased(t)
		})
	}
}

type deferredTestPool struct {
	t          *testing.T
	buf        []byte
	held       bool
	gets, puts int
}

func (p *deferredTestPool) Get() []byte {
	p.gets++
	if p.held {
		return nil
	}
	p.held = true
	return p.buf
}
func (p *deferredTestPool) Put(b []byte) {
	p.puts++
	if !p.held || len(b) != len(p.buf) || &b[0] != &p.buf[0] {
		p.t.Error("buffer returned twice or changed identity")
	}
	p.held = false
}

type deferredReadError struct{ err error }

func (f deferredReadError) ReadAt([]byte, int64) (int, error) { return 0, f.err }

func TestDeferredBufferPoolLifecycle(t *testing.T) {
	const block = 128 << 10
	for _, mode := range []string{"complete", "exhausted", "close-with-unread-data", "file-read-error"} {
		t.Run(mode, func(t *testing.T) {
			c, budget, dir := directHandlerCache(t, 2<<20)
			slot := &responseStageSlot{provider: c.(DirectStageProvider), budget: budget}
			ctx := context.WithValue(t.Context(), responseStageKey{}, slot)
			data := bytes.Repeat([]byte{42}, 3*block)
			p := deferredTestBody(t, ctx, dir, data)
			pool := &deferredTestPool{t: t, buf: make([]byte, block), held: mode == "exhausted"}
			r, err := p.OpenReaderWithBufferPool(pool)
			if err != nil {
				t.Fatal(err)
			}
			wantErr := errors.New("test file read failed")
			if mode == "file-read-error" {
				p.delivery.file.section = io.NewSectionReader(deferredReadError{wantErr}, 0, int64(len(data)))
			}
			p.armed.Store(true)
			switch mode {
			case "file-read-error":
				if _, e := io.Copy(io.Discard, r); !errors.Is(e, wantErr) {
					t.Fatalf("read error %v", e)
				}
			case "close-with-unread-data":
				var one [1]byte
				if _, e := io.ReadFull(r, one[:]); e != nil {
					t.Fatal(e)
				}
			default:
				got, e := io.ReadAll(r)
				if e != nil || !bytes.Equal(got, data) {
					t.Fatalf("incorrect delivery; size %d, err %v", len(got), e)
				}
			}
			if e := r.Close(); e != nil {
				t.Fatal(e)
			}
			if e := r.Close(); e != nil {
				t.Fatal(e)
			}
			if e := p.Close(); e != nil {
				t.Fatal(e)
			}
			if pool.gets != 1 {
				t.Fatalf("pool Get calls %d", pool.gets)
			}
			if mode == "exhausted" {
				if p.delivery.pipe != nil || pool.puts != 0 || !pool.held {
					t.Fatal("exhaustion did not select synchronous verification")
				}
			} else if p.delivery.pipe == nil || pool.puts != 1 || pool.held {
				t.Fatalf("borrowed buffer lifecycle: pipe=%t puts=%d held=%t", p.delivery.pipe != nil, pool.puts, pool.held)
			}
			budget.assertReleased(t)
		})
	}
}
