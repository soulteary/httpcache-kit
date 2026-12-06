//go:build linux || darwin

package httpcache

import (
	"bytes"
	"context"
	"errors"
	"os"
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
