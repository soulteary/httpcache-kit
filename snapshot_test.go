package httpcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

func snapshotDisk(t *testing.T, max, budget int64) *cache {
	t.Helper()
	c, err := NewDiskCacheWithConfig(t.TempDir(), &CacheConfig{Integrity: IntegritySHA256,
		VerifiedSnapshotMaxBytes: max, VerifiedSnapshotBudgetBytes: budget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*cache)
}

func TestSnapshotBudgetIncludesIdleAndLiveReaders(t *testing.T) {
	p := snapshotPool{maxBytes: 9, budget: 16}
	two := p.acquire(2)
	if len(two) != 2 {
		t.Fatal("two bytes rejected")
	}
	p.release(two)
	a := p.acquire(5)
	b := p.acquire(6)
	if len(a) != 5 || len(b) != 6 || cap(a) != 8 || cap(b) != 8 || p.activeBytes != 16 || p.idleBytes != 0 {
		t.Fatal("idle class was not evicted to admit two live buffers")
	}
	if p.acquire(1) != nil || p.acquire(10) != nil {
		t.Fatal("admitted over limit")
	}
	p.release(a)
	p.release(b)
	if large := p.acquire(9); len(large) != 9 || cap(large) != 9 {
		t.Fatal("non-power-of-two limit not usable")
	} else {
		p.release(large)
	}
	if p.idleBytes > p.budget || p.activeBytes != 0 {
		t.Fatal("reservations not released")
	}
	live := p.acquire(9)
	p.close()
	if p.idleBytes != 0 || p.activeBytes != 9 || p.acquire(1) != nil {
		t.Fatal("closed pool admitted or retained unused bytes")
	}
	p.release(live)
	if p.activeBytes != 0 || p.idleBytes != 0 {
		t.Fatal("closed pool retained the last live reader")
	}
}

func TestSnapshotParallelAdmissionAndClose(t *testing.T) {
	const size = 4096
	const readers = 32
	c := snapshotDisk(t, size, 4*size)
	if err := c.Store(NewResourceBytes(200, bytes.Repeat([]byte{13}, size), http.Header{}), "key"); err != nil {
		t.Fatal(err)
	}
	var admitted atomic.Int64
	var ready, done sync.WaitGroup
	ready.Add(readers)
	wait := make(chan struct{})
	for range readers {
		done.Go(func() {
			res, err := c.retrieveWithOptions("key", true, true)
			if err != nil {
				ready.Done()
				t.Error(err)
				return
			}
			body := res.ReadSeekCloser.(*headerRetainingBody).ReadSeekCloser
			if _, ok := body.(*snapshotBody); ok {
				admitted.Add(1)
			}
			ready.Done()
			<-wait
			data, err := io.ReadAll(res)
			if len(data) != size || err != nil {
				t.Errorf("body length = %d, err = %v", len(data), err)
			}
			if err := res.Close(); err != nil {
				t.Error(err)
			}
			if err := res.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	ready.Wait()
	if got := admitted.Load(); got != 4 {
		t.Errorf("%d admitted, want 4", got)
	}
	if c.snapshots.activeBytes != 4*size {
		t.Error("escrow did not cover held bodies")
	}
	close(wait)
	done.Wait()
	if c.snapshots.activeBytes != 0 || c.snapshots.idleBytes > 4*size {
		t.Fatal("response Close did not release budget")
	}
}

func TestSnapshotKeepsVerifiedBytesAndHeaderGeneration(t *testing.T) {
	c := snapshotDisk(t, 64, 128)
	const key = "generation"
	if err := c.Store(integrityFeatureResource("before"), key); err != nil {
		t.Fatal(err)
	}
	res, err := c.retrieveWithOptions(key, true, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Close() })
	original := res.storageRecord.file
	if err := os.WriteFile(integrityFeaturePath(c.diskRoot, bodyPrefix, key), []byte("BROKEN"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(res); string(got) != "before" || err != nil {
		t.Fatalf("snapshot changed: %q, %v", got, err)
	}
	if dup, err := c.retrieveWithOptions(key, true, true); !errors.Is(err, ErrNotFoundInCache) || dup != nil {
		t.Fatalf("second request reused the previous verification: %v", err)
	}
	if err := c.Store(integrityFeatureResource("second"), key); err != nil {
		t.Fatal(err)
	}
	if err := c.Freshen(res, key); err == nil {
		t.Fatal("stale snapshot freshened a replacement")
	}
	if _, err := original.Seek(0, io.SeekStart); err != nil {
		t.Fatal("header identity was released early", err)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := original.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatal("retained header still open", err)
	}
	if _, err := res.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatal("closed snapshot could read a reused buffer", err)
	}
	fresh, err := c.retrieveWithOptions(key, true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	for range 2 {
		previous := fresh.storageRecord.file
		if err := c.Freshen(fresh, key); err != nil {
			t.Fatal(err)
		}
		if _, err := previous.Seek(0, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("freshening leaked earlier header: %v", err)
		}
	}
}

func TestSnapshotShortAppendedAndDigestMismatch(t *testing.T) {
	for _, change := range []string{"truncated-body", "appended-body", "same-length-body"} {
		t.Run(change, func(t *testing.T) {
			c := snapshotDisk(t, 64, 64)
			if err := c.Store(integrityFeatureResource("correct"), "key"); err != nil {
				t.Fatal(err)
			}
			tracking := &peerHeaderTrackingVFS{VFS: c.fs}
			c.fs = tracking
			integrityFeatureTamperFile(t, c.diskRoot, "key", change)
			before := c.Stats()
			res, err := c.retrieveWithOptions("key", false, true)
			if res != nil || !errors.Is(err, ErrNotFoundInCache) {
				t.Fatalf("corruption returned resource=%v, err=%v", res, err)
			}
			after := c.Stats()
			if c.snapshots.activeBytes != 0 || before.HitCount != after.HitCount || before.MissCount != after.MissCount || tracking.opens.Load() != tracking.closes.Load() {
				t.Fatal("corrupt quiet lookup leaked budget/descriptors or changed counters")
			}
		})
	}
}

type snapshotFailReader struct{ err error }

func (r snapshotFailReader) Read(p []byte) (int, error) { return copy(p, "correct"), r.err }

func TestSnapshotPreservesReadErrorWithFinalBytes(t *testing.T) {
	errIO := errors.New("source unavailable")
	err := readSnapshot(snapshotFailReader{errIO}, make([]byte, 7), &integrityRecord{BodySHA256: sha256Text([]byte("correct"))})
	if !errors.Is(err, errIO) {
		t.Fatal("read failure was treated as successful verification", err)
	}
}

func TestSnapshotRequiresDiskRecordAndEligibleRequest(t *testing.T) {
	c := snapshotDisk(t, 64, 128)
	for _, tc := range []struct {
		name            string
		status          int
		snap, discovery bool
		vary            string
		want            bool
	}{
		{"ordinary", 200, true, true, "", true},
		{"vary-discovery", 200, true, true, "Accept", false},
		{"vary-selected", 200, true, false, "Accept", true},
		{"no-request", 200, false, false, "", false},
		{"non-200", 203, true, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.vary != "" {
				h.Set("Vary", tc.vary)
			}
			if err := c.Store(NewResourceBytes(tc.status, []byte("xyz"), h), tc.name); err != nil {
				t.Fatal(err)
			}
			res, err := c.retrieveForLookup(tc.name, true, tc.snap, tc.discovery)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			_, got := res.ReadSeekCloser.(*headerRetainingBody).ReadSeekCloser.(*snapshotBody)
			if got != tc.want {
				t.Fatalf("snapshot=%t want %t", got, tc.want)
			}
		})
	}
	for _, mode := range []IntegrityMode{IntegrityDisabled, IntegritySHA256} {
		t.Run(fmt.Sprintf("memory-%d", mode), func(t *testing.T) {
			m := NewMemoryCacheWithConfig(&CacheConfig{Integrity: mode, VerifiedSnapshotMaxBytes: 64, VerifiedSnapshotBudgetBytes: 64}).(*cache)
			defer func() { _ = m.Close() }()
			if err := m.Store(integrityFeatureResource("xyz"), "key"); err != nil {
				t.Fatal(err)
			}
			r, err := m.retrieveWithOptions("key", true, true)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			if m.snapshots.activeBytes != 0 {
				t.Fatal("memory VFS used native snapshot buffers")
			}
		})
	}
}

type snapshotInterruptedWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	abort  bool
}

func (w *snapshotInterruptedWriter) Write([]byte) (int, error) {
	w.cancel()
	if w.abort {
		panic(http.ErrAbortHandler)
	}
	return 0, context.Canceled
}

func TestSnapshotInterruptedDeliveryReleasesBudget(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("panic=%t", abort), func(t *testing.T) {
			c := snapshotDisk(t, 64, 64)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://cache.test/pool.deb", nil)
			r := integrityFeatureResource("package")
			r.Header().Set("Content-Type", "application/octet-stream")
			if err := c.Store(r, NewRequestKey(req).String()); err != nil {
				t.Fatal(err)
			}
			h := NewHandler(c, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected origin") }))
			w := &snapshotInterruptedWriter{httptest.NewRecorder(), cancel, abort}
			func() {
				defer func() {
					got := recover()
					if (abort && got != http.ErrAbortHandler) || (!abort && got != nil) {
						t.Errorf("unexpected panic: %v", got)
					}
				}()
				h.ServeHTTP(w, req)
			}()
			if ctx.Err() == nil {
				t.Fatal("response body never reached client")
			}
			if c.snapshots.activeBytes != 0 || c.snapshots.idleBytes == 0 {
				t.Fatal("interrupted delivery retained snapshot capacity")
			}
		})
	}
}

func TestSnapshotConcurrentReadAndClose(t *testing.T) {
	c := snapshotDisk(t, 8, 8)
	if err := c.Store(integrityFeatureResource("original"), "key"); err != nil {
		t.Fatal(err)
	}
	old, err := c.retrieveWithOptions("key", true, true)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(start)
		buf := make([]byte, 8)
		for {
			if _, err := old.Seek(0, io.SeekStart); errors.Is(err, os.ErrClosed) {
				return
			} else if err != nil {
				t.Error(err)
				return
			}
			n, err := old.Read(buf)
			if errors.Is(err, os.ErrClosed) {
				return
			}
			if err != nil || string(buf[:n]) != "original" {
				t.Errorf("closed reader exposed reused storage: %q, %v", buf[:n], err)
				return
			}
		}
	}()
	<-start
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Store(integrityFeatureResource("replaced"), "key"); err != nil {
		t.Fatal(err)
	}
	fresh, err := c.retrieveWithOptions("key", true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	<-done
	if _, err := old.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read after reuse: %v", err)
	}
}

func TestSnapshotSkipsLegacyDiskBody(t *testing.T) {
	backend, err := NewDiskCacheWithConfig(t.TempDir(), &CacheConfig{VerifiedSnapshotMaxBytes: 64, VerifiedSnapshotBudgetBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()
	c := backend.(*cache)
	if err := c.Store(integrityFeatureResource("legacy"), "key"); err != nil {
		t.Fatal(err)
	}
	res, err := c.retrieveWithOptions("key", true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	got, err := io.ReadAll(res)
	if err != nil || string(got) != "legacy" || c.snapshots.activeBytes != 0 || c.snapshots.idleBytes != 0 {
		t.Fatalf("legacy retrieval: %q, %v", got, err)
	}
}
