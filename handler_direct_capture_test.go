package httpcache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type captureTestBudget struct {
	featureBudget
	denyBuffer, denyGroup bool
	refused               atomic.Int32
}

type captureTestLease struct {
	StagingLease
	kind   StageKind
	budget *captureTestBudget
}

func (b *captureTestBudget) NewLease(ctx context.Context, kind StageKind) (StagingLease, error) {
	l, err := b.featureBudget.NewLease(ctx, kind)
	if err != nil {
		return nil, err
	}
	return &captureTestLease{l, kind, b}, nil
}

func (l *captureTestLease) Reserve(n int64) error {
	if l.kind == StageHandlerBuffer && l.budget.denyBuffer ||
		l.kind == StageHandlerBody && n == captureChunkSize && l.budget.denyGroup {
		l.budget.refused.Add(1)
		return ErrStagingBudgetExceeded
	}
	return l.StagingLease.Reserve(n)
}

type captureFlushRecorder struct {
	*httptest.ResponseRecorder
	offsets []int
}

func (w *captureFlushRecorder) Flush() {
	w.offsets = append(w.offsets, w.Body.Len())
	w.ResponseRecorder.Flush()
}

func TestDirectCaptureLargeWritesUseIncomingBuffer(t *testing.T) {
	const size = 2 << 20
	c, budget, dir := directHandlerCache(t, size+1024)
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*47 + i/19)
	}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Cache-Control", "max-age=3600")
		for _, block := range [][]byte{data[:4096], data[4096 : 1<<20], data[1<<20:]} {
			if _, err := w.Write(block); err != nil {
				t.Error(err)
				return
			}
		}
	})
	h := NewHandlerWithOptions(c, upstream, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
	req := httptest.NewRequest(http.MethodGet, "http://mirror.test/large-writes", nil)
	dst := &captureFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(dst, req)
	h.writes.Wait()
	if !bytes.Equal(dst.Body.Bytes(), data) {
		t.Fatal("client body changed")
	}
	checkDirectHandlerEntry(t, c, req, true, string(data))
	budget.assertReleased(t)
	if !slices.Equal(dst.offsets, []int{0, 4 << 10}) {
		t.Fatalf("flushes after %v bytes", dst.offsets)
	}
	if slices.Contains(budget.kinds, StageHandlerBuffer) {
		t.Fatalf("large writes allocated a capture buffer: %v", budget.kinds)
	}
}

func TestFixedResponseKeepsNormalFlushPolicyWithDirectStageOff(t *testing.T) {
	c, budget, dir := directHandlerCache(t, 1<<20)
	body := strings.Repeat("x", 32<<10)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Cache-Control", "max-age=3600")
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	})
	h := NewHandlerWithOptions(c, upstream, &HandlerOptions{StagingBudget: budget, TempDir: dir})
	req := httptest.NewRequest(http.MethodGet, "http://mirror.test/fixed", nil)
	dst := &captureFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(dst, req)
	h.writes.Wait()
	if dst.Body.String() != body || len(dst.offsets) != 0 {
		t.Fatalf("default handler wrote %d bytes with flushes at %v", dst.Body.Len(), dst.offsets)
	}
	checkDirectHandlerEntry(t, c, req, true, body)
	budget.assertReleased(t)
}

type failingCaptureFlush struct {
	*httptest.ResponseRecorder
	failAt int
	calls  int
	err    error
}

func (w *failingCaptureFlush) FlushError() error {
	w.calls++
	if w.calls == w.failAt {
		return w.err
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestDirectCaptureStartupFlushFailureAbandonsPublication(t *testing.T) {
	for _, tc := range []struct {
		name       string
		call, sent int
	}{{"headers", 1, 0}, {"first body", 2, 4 << 10}} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Repeat([]byte("h"), 64<<10)
			c, budget, dir := directHandlerCache(t, int64(len(data))+1024)
			failure := errors.New("client flush failed")
			dst := &failingCaptureFlush{ResponseRecorder: httptest.NewRecorder(), failAt: tc.call, err: failure}
			var writeErr error
			h := NewHandlerWithOptions(c, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.Header().Set("Cache-Control", "max-age=3600")
				_, writeErr = w.Write(data)
			}), &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
			req := httptest.NewRequest(http.MethodGet, "http://mirror.test/failed-flush", nil)
			h.ServeHTTP(dst, req)
			h.writes.Wait()
			if !errors.Is(writeErr, failure) || dst.Body.Len() != tc.sent {
				t.Fatalf("client got %d bytes; write error %v", dst.Body.Len(), writeErr)
			}
			checkDirectHandlerEntry(t, c, req, false, "")
			budget.assertReleased(t)
		})
	}
}

func TestDirectCaptureBoundedGroups(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native direct staging requires directory locking")
	}
	payload := make([]byte, 704<<10+7)
	for i := range payload {
		payload[i] = byte(i*89 + i/13)
	}

	for _, tc := range []struct {
		name     string
		denyMem  bool
		denyDisk bool
		cancel   bool
		cached   bool
	}{
		{"exact peak", false, false, false, true},
		{"optional scratch refused", true, false, false, true},
		{"one group refused", false, true, false, false},
		{"canceled with pending data", false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			b := &captureTestBudget{featureBudget: featureBudget{limit: int64(len(payload)) + 1024},
				denyBuffer: tc.denyMem, denyGroup: tc.denyDisk}
			c, err := NewDiskCacheWithConfig(dir, &CacheConfig{Integrity: IntegritySHA256, DirectStage: true, StagingBudget: b})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://origin.test/group", nil)
			h := NewHandlerWithOptions(c, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.Header().Set("Cache-Control", "max-age=3600")
				const chunk = 17<<10 + 1
				for i := 0; i < len(payload); i += chunk {
					_, _ = w.Write(payload[i:min(i+chunk, len(payload))])
					if tc.cancel && i == 9*chunk {
						cancel()
					}
				}
			}), &HandlerOptions{DirectStage: true, StagingBudget: b, TempDir: dir})
			out := httptest.NewRecorder()
			h.ServeHTTP(out, req)
			h.writes.Wait()
			if !bytes.Equal(out.Body.Bytes(), payload) {
				t.Fatalf("downstream received %d bytes", out.Body.Len())
			}
			checkDirectHandlerEntry(t, c, req, tc.cached, string(payload))
			b.assertReleased(t)
			if !slices.Contains(b.kinds, StageHandlerBuffer) {
				t.Fatalf("did not exercise grouping: %v", b.kinds)
			}
			if (tc.denyMem || tc.denyDisk) && b.refused.Load() != 1 {
				t.Fatalf("admission rejection retried %d times", b.refused.Load())
			}
			if tc.cached {
				header, err := os.Stat(filepath.Join(dir, headerPrefix, formatPrefix, hashKey(NewRequestKey(req).String())))
				if err != nil {
					t.Fatal(err)
				}
				if want := int64(len(payload)) + header.Size(); b.peak != want {
					t.Fatalf("peak = %d, want body + header = %d", b.peak, want)
				}
			}
		})
	}
}

func TestDirectCaptureWithoutStagingBudget(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native direct staging requires directory locking")
	}
	dir := t.TempDir()
	c, err := NewDiskCacheWithConfig(dir, &CacheConfig{Integrity: IntegritySHA256, DirectStage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	payload := bytes.Repeat([]byte("0123456789abcde"), 65536)
	h := NewHandlerWithOptions(c, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Cache-Control", "max-age=3600")
		const chunk = 16 << 10
		for off := 0; off < len(payload); off += chunk {
			if _, err := w.Write(payload[off:min(off+chunk, len(payload))]); err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
				return
			}
		}
	}), &HandlerOptions{DirectStage: true, TempDir: dir})
	req := httptest.NewRequest(http.MethodGet, "http://mirror.test/unbudgeted", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	h.writes.Wait()
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	if res.Header.Get("Content-Length") != strconv.Itoa(len(payload)) || res.Header.Get("Trailer") != "" {
		t.Fatalf("unbudgeted response framing changed: %v", res.Header)
	}
	checkDirectHandlerEntry(t, c, req, true, string(payload))
}
