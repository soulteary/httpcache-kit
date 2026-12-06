//go:build linux || darwin

package httpcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	logger "github.com/soulteary/logger-kit/v3"
)

type fixedCleanupLog chan struct{}

func (seen fixedCleanupLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("failed to clean deferred response file")) {
		select {
		case seen <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

type fixedCleanupBudget struct {
	*featureBudget
	bodyCloses atomic.Int32
}

func (b *fixedCleanupBudget) NewLease(ctx context.Context, kind StageKind) (StagingLease, error) {
	l, err := b.featureBudget.NewLease(ctx, kind)
	if err != nil || kind != StageHandlerBody {
		return l, err
	}
	return &fixedCleanupLease{l, &b.bodyCloses}, nil
}

type fixedCleanupLease struct {
	StagingLease
	closes *atomic.Int32
}

func (l *fixedCleanupLease) Close() { l.closes.Add(1); l.StagingLease.Close() }

func TestFixedCloseRetriesCleanupWithReservation(t *testing.T) {
	const body = "staged body with a retained disk charge"
	dir := t.TempDir()
	b := &featureBudget{limit: int64(len(body)) + 512}
	budget := &fixedCleanupBudget{featureBudget: b}
	c := directCache(t, dir, budget)
	failed := make(fixedCleanupLog, 1)
	cfg := logger.DefaultConfig()
	cfg.Output = failed
	h := NewHandlerWithOptions(c, &fixedCloseOrigin{body: body}, &HandlerOptions{
		DirectStage: true, DeferFixedStageClose: true, StagingBudget: budget, TempDir: dir, Logger: logger.New(cfg),
	})
	h.fixedCloseSlots = make(chan struct{}, 1)
	type movedFile struct {
		path string
		err  error
	}
	moved := make(chan movedFile, 1)
	var closes atomic.Int32
	h.closeFixedStage = func(f *os.File) error {
		closes.Add(1)
		path := f.Name()
		err := os.Rename(path, path+".held")
		if err == nil {
			err = os.WriteFile(path, []byte("different inode"), 0600)
		}
		moved <- movedFile{path, err}
		return errors.Join(f.Close(), syscall.EIO, err)
	}
	first := fetchFixedRecorder(h, "/held")
	if first.Header().Get(CacheStagingHeader) != "PENDING" {
		t.Fatalf("outcome = %v", first.Header())
	}
	var file movedFile
	select {
	case file = <-moved:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not reach close")
	}
	if file.err != nil {
		t.Fatal(file.err)
	}
	restore := sync.OnceValue(func() error { return os.Rename(file.path+".held", file.path) })
	done := make(chan struct{})
	go func() { h.writes.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = restore()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("cleanup did not drain")
		}
	})
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not report the substituted inode")
	}
	decoy, err := os.ReadFile(file.path)
	if err != nil || string(decoy) != "different inode" {
		t.Fatalf("cleanup touched a different inode: %q, %v", decoy, err)
	}
	b.mu.Lock()
	held := b.used
	b.mu.Unlock()
	if held != int64(len(body)) || len(h.fixedCloseSlots) != 1 || budget.bodyCloses.Load() != 0 {
		t.Fatalf("failed cleanup: held=%d slots=%d releases=%d", held, len(h.fixedCloseSlots), budget.bodyCloses.Load())
	}
	if err = restore(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("restoring the inode did not permit cleanup")
	}
	if _, err = os.Stat(file.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remaining stage: %v", err)
	}
	if len(h.fixedCloseSlots) != 0 || budget.bodyCloses.Load() != 1 || closes.Load() != 1 {
		t.Fatalf("after cleanup: slots=%d releases=%d writer closes=%d", len(h.fixedCloseSlots), budget.bodyCloses.Load(), closes.Load())
	}
	b.assertReleased(t)
}

// The newer object or the invalidation marker may disappear before the
// pending writer returns. Neither event makes the older candidate current.
func TestFixedCloseAfterSupersedingStateIsRemoved(t *testing.T) {
	for _, kind := range []string{"evicted replacement", "expired replacement", "expired invalidation"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			budget := &featureBudget{limit: 2 << 20}
			backend, err := NewDiskCacheWithConfig(dir, &CacheConfig{
				DirectStage: true, Integrity: IntegritySHA256, StagingBudget: budget,
				MaxSize: 4096, TTL: time.Hour, StaleMapTTL: time.Hour,
			})
			if err != nil {
				t.Fatal(err)
			}
			c := backend.(*cache)
			t.Cleanup(func() { _ = c.Close() })
			h := NewHandlerWithOptions(c, &fixedCloseOrigin{body: "obsolete"}, &HandlerOptions{
				DirectStage: true, DeferFixedStageClose: true, TempDir: dir, StagingBudget: budget,
			})
			started, release := holdFirstFixedClose(t, h)
			req := httptest.NewRequest(http.MethodGet, "/object", nil)
			key := NewRequestKey(req).String()
			dst := fetchFixedRecorder(h, "/object")
			if dst.Header().Get(CacheStagingHeader) != "PENDING" {
				t.Fatal(dst.Header())
			}
			<-started
			future := Clock().Add(2 * time.Hour)
			if kind == "expired invalidation" {
				c.Invalidate(key)
				if n := c.cleanupStaleMap(future); n != 1 {
					t.Fatalf("expired %d markers", n)
				}
			} else {
				newer := strings.Repeat("n", 2500)
				if err := c.Store(storedResource(newer), key); err != nil {
					t.Fatal(err)
				}
				checkDirectHandlerEntry(t, c, req, true, newer)
				if kind == "expired replacement" {
					n, _, complete := c.cleanupTTLExpired(future)
					if n != 1 || !complete {
						t.Fatalf("expired %d objects, complete=%t", n, complete)
					}
				} else if err := c.Store(storedResource(strings.Repeat("u", 3000)), "another"); err != nil {
					t.Fatal(err)
				}
			}
			checkDirectHandlerEntry(t, c, req, false, "")
			release()
			h.writes.Wait()
			checkDirectHandlerEntry(t, c, req, false, "")
			budget.assertReleased(t)
		})
	}
}

func TestFixedCloseIndependentPublications(t *testing.T) {
	const body = "independent package"
	dir := t.TempDir()
	b := &featureBudget{limit: 1 << 20}
	c := directCache(t, dir, b)
	h := NewHandlerWithOptions(c, &fixedCloseOrigin{body: body}, &HandlerOptions{
		DirectStage: true, DeferFixedStageClose: true, StagingBudget: b, TempDir: dir,
	})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { resume(); h.writes.Wait() })
	h.closeFixedStage = func(f *os.File) error { <-release; return f.Close() }
	paths := make([]string, cap(h.fixedCloseSlots))
	for i := range paths {
		paths[i] = fmt.Sprintf("/object-%d", i)
		w := fetchFixedRecorder(h, paths[i])
		if w.Header().Get(CacheStagingHeader) != "PENDING" {
			t.Fatal(w.Header())
		}
	}
	c.Invalidate("unrelated")
	resume()
	h.writes.Wait()
	for _, path := range paths {
		checkDirectHandlerEntry(t, c, httptest.NewRequest(http.MethodGet, path, nil), true, body)
	}
	if n := len(c.fixedStages); n != 0 {
		t.Fatalf("retained %d completed handoffs", n)
	}
	b.assertReleased(t)
}

type mismatchedFixedKey struct{ *cache }

func (mismatchedFixedKey) FixedStageStoreKey(key string) string { return "wrong:" + key }

func TestFixedCloseRejectsMismatchedNativeKey(t *testing.T) {
	dir := t.TempDir()
	b := &featureBudget{limit: 4096}
	c := directCache(t, dir, b)
	h := NewHandlerWithOptions(mismatchedFixedKey{c}, &fixedCloseOrigin{body: "candidate"}, &HandlerOptions{
		DirectStage: true, DeferFixedStageClose: true, StagingBudget: b, TempDir: dir,
	})
	w := fetchFixedRecorder(h, "/object")
	if w.Header().Get(CacheStagingHeader) != "PENDING" {
		t.Fatal(w.Header())
	}
	h.writes.Wait()
	checkDirectHandlerEntry(t, c, httptest.NewRequest(http.MethodGet, "/object", nil), false, "")
	if n := len(c.fixedStages); n != 0 {
		t.Fatalf("retained %d failed handoffs", n)
	}
	b.assertReleased(t)
}

func TestFixedStageFenceSharedByOverlappingHandoffs(t *testing.T) {
	c := directCache(t, t.TempDir(), &featureBudget{limit: 1 << 20})
	a := c.watchFixedStage("object")
	b := c.watchFixedStage("object")
	c.releaseFixedStage(a)
	if c.fixedStages["object"] != b {
		t.Fatal("releasing one candidate disabled another pending writer")
	}
	if err := c.Store(storedResource("replacement"), "object"); err != nil {
		t.Fatal(err)
	}
	next := c.watchFixedStage("object")
	c.releaseFixedStage(b)
	if next == b || c.fixedStages["object"] != next {
		t.Fatal("the superseded writer released a later handoff")
	}
	c.releaseFixedStage(next)
	if len(c.fixedStages) != 0 {
		t.Fatal("references remain after all candidates finished")
	}
}
