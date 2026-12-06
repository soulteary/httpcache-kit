package httpcache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fixedCloseOrigin mimics a transport offering the origin response and a proxy
// selecting it before forwarding headers. Requests to other URLs use different
// keys but otherwise follow the same cache path.
type fixedCloseOrigin struct {
	body  string
	calls atomic.Int32
}

func (o *fixedCloseOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.calls.Add(1)
	h := w.Header()
	h.Set("Content-Length", strconv.Itoa(len(o.body)))
	h.Set("Cache-Control", "max-age=3600")
	res := &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(o.body)), Header: h.Clone(), Request: r}
	OfferFixedLengthResponse(r.Context(), res)
	SelectResponseStage(r.Context(), res)
	_, _ = io.WriteString(w, o.body)
}

type fixedWire struct {
	net.Conn
	r *bufio.Reader
}

func dialFixedWire(t *testing.T, server *httptest.Server) fixedWire {
	t.Helper()
	c, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return fixedWire{c, bufio.NewReader(c)}
}

func (c fixedWire) get(t *testing.T, path string) *http.Response {
	t.Helper()
	if err := c.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(c.Conn, "GET %s HTTP/1.1\r\nHost: cache.test\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(c.r, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func readFixedBody(res *http.Response, want string) error {
	b, err := io.ReadAll(res.Body)
	if err = errors.Join(err, res.Body.Close()); err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK || string(b) != want {
		return fmt.Errorf("status %d, body length %d, expected %d bytes", res.StatusCode, len(b), len(want))
	}
	return nil
}

func TestFixedCloseHTTPCompletion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deferred bool
		failure  error
	}{
		{"deferred", true, nil}, {"late close failure", true, syscall.EIO}, {"synchronous", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &fixedCloseOrigin{body: strings.Repeat("0123456789abcdef", 4096)}
			c, b, dir := directHandlerCache(t, int64(len(o.body)+1024))
			h := NewHandlerWithOptions(c, o, &HandlerOptions{DirectStage: true, DeferFixedStageClose: tc.deferred, StagingBudget: b, TempDir: dir})
			metrics := new(nativeMissStatsMetrics)
			h.SetMetrics(metrics)
			entered, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			var closes atomic.Int32
			h.closeFixedStage = func(f *os.File) error {
				if closes.Add(1) == 1 {
					close(entered)
					<-resume
					return errors.Join(f.Close(), tc.failure)
				}
				return f.Close()
			}
			mux := http.NewServeMux()
			mux.Handle("/", h)
			mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "pong") })
			server := httptest.NewServer(mux)
			t.Cleanup(func() { unblock(); server.Close(); h.writes.Wait() })
			wire := dialFixedWire(t, server)
			res := wire.get(t, "/object")
			if res.Header.Get(CacheHeader) != "MISS" || !slices.Contains(res.TransferEncoding, "chunked") {
				t.Fatalf("expected chunked MISS: %v %v", res.Header, res.TransferEncoding)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("file close was not reached")
			}
			read := make(chan error, 1)
			go func() { read <- readFixedBody(res, o.body) }()
			req := httptest.NewRequest(http.MethodGet, "/object", nil)
			checkDirectHandlerEntry(t, c, req, false, "")
			b.mu.Lock()
			held := b.used
			b.mu.Unlock()
			if held != int64(len(o.body)) {
				t.Fatalf("held during close = %d, want %d", held, len(o.body))
			}
			if tc.deferred {
				if err := <-read; err != nil {
					t.Fatalf("while file close was blocked: %v", err)
				}
				if res.Trailer.Get(CacheStagingHeader) != "PENDING" {
					t.Fatalf("received trailers %v", res.Trailer)
				}
				// Reading and reusing this very same HTTP/1.1 connection requires
				// the terminating zero chunk, trailers, and final empty line.
				if err := readFixedBody(wire.get(t, "/ping"), "pong"); err != nil {
					t.Fatal(err)
				}
				checkDirectHandlerEntry(t, c, req, false, "")
				unblock()
			} else {
				select {
				case err := <-read:
					t.Fatalf("synchronous response finished before close: %v", err)
				case <-time.After(40 * time.Millisecond):
				}
				unblock()
				if err := <-read; err != nil {
					t.Fatal(err)
				}
				if res.Trailer.Get(CacheStagingHeader) != "ADMITTED" {
					t.Fatalf("received trailers %v", res.Trailer)
				}
			}
			h.writes.Wait()
			b.assertReleased(t)
			checkDirectHandlerEntry(t, c, req, tc.failure == nil, o.body)
			expectedFailures := int64(0)
			if tc.failure != nil {
				expectedFailures = 1
			}
			if metrics.storeFailures.Load() != expectedFailures {
				t.Fatalf("recorded %d store failures, want %d", metrics.storeFailures.Load(), expectedFailures)
			}
			if closes.Load() != 1 {
				t.Fatalf("writer closed %d times", closes.Load())
			}
			second := wire.get(t, "/object")
			if err := readFixedBody(second, o.body); err != nil {
				t.Fatal(err)
			}
			want, count := "HIT", int32(1)
			if tc.failure != nil {
				want, count = "MISS", 2
			}
			if second.Header.Get(CacheHeader) != want || o.calls.Load() != count {
				t.Fatalf("retry = %v, calls = %d", second.Header, o.calls.Load())
			}
			h.writes.Wait()
		})
	}
}

// holdFirstFixedClose leaves one real file open until the caller releases it.
// Subsequent synchronously sealed files can still complete under slot pressure.
func holdFirstFixedClose(t *testing.T, h *Handler) (<-chan *os.File, func()) {
	t.Helper()
	started := make(chan *os.File, 1)
	resume := make(chan struct{})
	var first atomic.Bool
	unblock := sync.OnceFunc(func() { close(resume) })
	h.closeFixedStage = func(f *os.File) error {
		if first.CompareAndSwap(false, true) {
			started <- f
			<-resume
		}
		return f.Close()
	}
	t.Cleanup(func() { unblock(); h.writes.Wait() })
	return started, unblock
}

func fetchFixedRecorder(h *Handler, path string) *httptest.ResponseRecorder {
	dst := httptest.NewRecorder()
	h.ServeHTTP(dst, httptest.NewRequest(http.MethodGet, path, nil))
	return dst
}

func TestFixedClosePendingWork(t *testing.T) {
	for _, kind := range []string{"competing quota", "saturated slots", "purge", "invalidation", "replacement", "changed file", "shutdown"} {
		t.Run(kind, func(t *testing.T) {
			body := strings.Repeat("abcdefgh", 1024)
			limit := int64(len(body) * 4)
			if kind == "competing quota" {
				limit = int64(len(body) + 1024)
			}
			c, b, dir := directHandlerCache(t, limit)
			o := &fixedCloseOrigin{body: body}
			h := NewHandlerWithOptions(c, o, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, StagingBudget: b, TempDir: dir})
			if kind == "saturated slots" {
				h.fixedCloseSlots = make(chan struct{}, 1)
			}
			started, release := holdFirstFixedClose(t, h)
			req := httptest.NewRequest(http.MethodGet, "/file", nil)
			key := NewRequestKey(req).String()
			first := fetchFixedRecorder(h, "/file")
			if first.Header().Get(CacheStagingHeader) != "PENDING" {
				t.Fatalf("outcome = %v", first.Header())
			}
			var writer *os.File
			select {
			case writer = <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("writer close not reached")
			}
			switch kind {
			case "competing quota", "saturated slots":
				dst := fetchFixedRecorder(h, "/other")
				status := "SKIP"
				if kind == "saturated slots" {
					status = "ADMITTED"
				}
				if dst.Body.String() != body || dst.Header().Get(CacheStagingHeader) != status {
					t.Fatalf("competing response = %v, bytes %d", dst.Header(), dst.Body.Len())
				}
			case "purge":
				if err := c.Purge(); err != nil {
					t.Fatal(err)
				}
			case "invalidation":
				c.Invalidate(key)
			case "replacement":
				if err := c.Store(storedResource("newer"), key); err != nil {
					t.Fatal(err)
				}
			case "changed file":
				if err := os.WriteFile(writer.Name(), []byte(strings.Repeat("x", len(body))), 0600); err != nil {
					t.Fatal(err)
				}
				past := time.Unix(1234567890, 0)
				if err := os.Chtimes(writer.Name(), past, past); err != nil {
					t.Fatal(err)
				}
			case "shutdown":
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
				defer cancel()
				if err := h.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("shutdown with held writer = %v", err)
				}
			}
			release()
			h.writes.Wait()
			b.assertReleased(t)
			switch kind {
			case "competing quota", "saturated slots":
				checkDirectHandlerEntry(t, c, req, true, body)
			case "replacement":
				checkDirectHandlerEntry(t, c, req, true, "newer")
			default:
				checkDirectHandlerEntry(t, c, req, false, "")
			}
		})
	}
}

func TestFixedCloseRetainsMissFlight(t *testing.T) {
	o := &fixedCloseOrigin{body: "package"}
	c, b, dir := directHandlerCache(t, 1<<20)
	h := NewHandlerWithOptions(c, o, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, StagingBudget: b, TempDir: dir})
	m := &handlerHerdMetrics{seen: make(chan struct{}, 1)}
	h.SetMetrics(m)
	_, release := holdFirstFixedClose(t, h)
	first := fetchFixedRecorder(h, "/object")
	<-m.seen
	if first.Header().Get(CacheStagingHeader) != "PENDING" {
		t.Fatal(first.Header())
	}
	second := make(chan *httptest.ResponseRecorder, 1)
	go func() { second <- fetchFixedRecorder(h, "/object") }()
	select {
	case <-m.seen:
	case <-time.After(5 * time.Second):
		t.Fatal("second request did not reach miss handling")
	}
	select {
	case r := <-second:
		t.Fatalf("duplicate fill ended while close was blocked: %v", r.Header())
	case <-time.After(25 * time.Millisecond):
	}
	release()
	select {
	case dst := <-second:
		if dst.Header().Get(CacheHeader) != "HIT" || dst.Body.String() != o.body {
			t.Fatal(dst.Header())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second request still waiting for publication")
	}
	if o.calls.Load() != 1 {
		t.Fatalf("origin calls = %d", o.calls.Load())
	}
}
