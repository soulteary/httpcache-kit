//go:build linux || darwin

package httpcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const directKey = "GET:http://mirror.test/package.deb"

func directCache(t *testing.T, dir string, budget StagingBudget) *cache {
	t.Helper()
	c, err := NewDiskCacheWithConfig(dir, &CacheConfig{Integrity: IntegritySHA256, DirectStage: true, StagingBudget: budget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*cache)
}

func sealedPackage(t *testing.T, c *cache, value string) *SealedBody {
	t.Helper()
	w, err := c.NewDirectStage(t.Context(), c.diskRoot, StageHandlerBody, c.config.StagingBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if _, err = io.WriteString(w, value); err != nil {
		t.Fatal(err)
	}
	s, err := w.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("extra")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("write after seal: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func directResource(body *SealedBody) *Resource {
	h := http.Header{"Content-Length": {fmt.Sprint(body.Size())}}
	return NewResource(200, body, h)
}

func readPackage(t *testing.T, c *cache, key string) string {
	t.Helper()
	res, err := c.Retrieve(key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	got, err := io.ReadAll(res)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func TestDirectStagePublishesSameFileWithOneBodyCharge(t *testing.T) {
	budget := &featureBudget{limit: 1 << 20}
	c := directCache(t, t.TempDir(), budget)
	const payload = "complete verified package"
	body := sealedPackage(t, c, payload)
	identity := body.data.identity
	if body.SHA256() != sha256.Sum256([]byte(payload)) {
		t.Fatal("incorrect sealed digest")
	}
	reader, err := body.OpenReader()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if _, err = reader.Seek(9, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if err := c.Store(directResource(body), directKey); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(c.diskRoot, bodyPrefix, formatPrefix, hashKey(directKey))
	final, err := os.Stat(target)
	if err != nil || !os.SameFile(final, identity) {
		t.Fatalf("published a different inode: %v", err)
	}
	if got := readPackage(t, c, directKey); got != payload {
		t.Fatalf("cached %q", got)
	}
	tail, err := io.ReadAll(reader)
	if err != nil || string(tail) != payload[9:] {
		t.Fatalf("delivery cursor moved: %q %v", tail, err)
	}
	budget.assertReleased(t)
	if got := fmt.Sprint(budget.kinds); got != "[handler-body cache-header]" {
		t.Fatalf("stage leases = %s", got)
	}
}

func TestDirectStageAbandonHoldsChargeThroughFinalReader(t *testing.T) {
	budget := &featureBudget{limit: 8192}
	c := directCache(t, t.TempDir(), budget)
	body := sealedPackage(t, c, "abc")
	delivery, err := body.OpenReader()
	if err != nil {
		t.Fatal(err)
	}
	c.config.MaxSize = 1
	if err := c.Store(directResource(body), directKey); err == nil {
		t.Fatal("persistent capacity ignored")
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if budget.used != 3 || budget.active != 1 {
		t.Fatalf("prematurely released bytes: %+v", budget)
	}
	got, err := io.ReadAll(delivery)
	if err != nil || string(got) != "abc" {
		t.Fatalf("delivery after cache refusal: %q %v", got, err)
	}
	if err := delivery.Close(); err != nil {
		t.Fatal(err)
	}
	budget.assertReleased(t)
}

func TestDirectStageConcurrentLastReservation(t *testing.T) {
	const blockSize = 32 << 10
	budget := &featureBudget{limit: blockSize}
	c := directCache(t, t.TempDir(), budget)
	stages := make([]*DirectStage, 32)
	for i := range stages {
		var err error
		stages[i], err = c.NewDirectStage(t.Context(), c.diskRoot, StageHandlerBody, budget)
		if err != nil {
			t.Fatal(err)
		}
	}
	block := make([]byte, blockSize)
	start := make(chan struct{})
	var group sync.WaitGroup
	var admitted atomic.Int32
	for _, s := range stages {
		group.Go(func() {
			<-start
			n, err := s.Write(block)
			switch {
			case n == blockSize && err == nil:
				admitted.Add(1)
			case n == 0 && errors.Is(err, ErrStagingBudgetExceeded):
			default:
				t.Errorf("partial admission: n=%d err=%v", n, err)
			}
		})
	}
	close(start)
	group.Wait()
	if admitted.Load() != 1 || budget.used != blockSize {
		t.Fatalf("admitted %d, retained %d", admitted.Load(), budget.used)
	}
	for _, s := range stages {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	budget.assertReleased(t)
}

func TestDirectStageRefusesIncompleteOrChangedCandidate(t *testing.T) {
	for _, mode := range []string{"short", "long", "replacement", "partial-write"} {
		t.Run(mode, func(t *testing.T) {
			budget := &featureBudget{limit: 8192}
			c := directCache(t, t.TempDir(), budget)
			if err := c.Store(storedResource("old"), directKey); err != nil {
				t.Fatal(err)
			}
			if mode == "partial-write" {
				budget.limit = 3
				budget.peak = 0
				stage, err := c.NewDirectStage(t.Context(), c.diskRoot, StageHandlerBody, budget)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = io.WriteString(stage, "one"); err != nil {
					t.Fatal(err)
				}
				if _, err = io.WriteString(stage, "two"); !errors.Is(err, ErrStagingBudgetExceeded) {
					t.Fatalf("reserve: %v", err)
				}
				if _, err = stage.Seal(); !errors.Is(err, ErrStagingBudgetExceeded) {
					t.Fatalf("sealed incomplete file: %v", err)
				}
				if err = stage.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				body := sealedPackage(t, c, "new")
				res := directResource(body)
				switch mode {
				case "short":
					res.Header().Set("Content-Length", "4")
				case "long":
					res.Header().Set("Content-Length", "2")
				case "replacement":
					path := body.data.path
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.Store(res, directKey); err == nil {
					t.Fatal("published invalid file")
				}
				if err := body.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if got := readPackage(t, c, directKey); got != "old" {
				t.Fatalf("previous generation: %q", got)
			}
			budget.assertReleased(t)
		})
	}
}

type shortDirectWrite struct{ io.Writer }

func (w shortDirectWrite) Write(p []byte) (int, error) {
	return w.Writer.Write(p[:len(p)/2])
}

func TestDirectStageShortWriteReturnsUnusedReservation(t *testing.T) {
	budget := &featureBudget{limit: 4}
	c := directCache(t, t.TempDir(), budget)
	s, err := c.NewDirectStage(t.Context(), c.diskRoot, StageHandlerBody, budget)
	if err != nil {
		t.Fatal(err)
	}
	s.writer.w = shortDirectWrite{s.file}
	n, err := io.WriteString(s, "four")
	if n != 2 || !errors.Is(err, io.ErrShortWrite) || budget.used != 2 {
		t.Fatalf("short write = %d, %v, retained %d", n, err, budget.used)
	}
	if _, err := s.Seal(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("sealed short write: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	budget.assertReleased(t)
}

func TestDirectStageMultipleKeysUseNormalTransaction(t *testing.T) {
	budget := &featureBudget{limit: 8192}
	c := directCache(t, t.TempDir(), budget)
	body := sealedPackage(t, c, "variant")
	if err := c.Store(directResource(body), directKey, "varied:"+directKey); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{directKey, "varied:" + directKey} {
		if got := readPackage(t, c, key); got != "variant" {
			t.Fatal(got)
		}
	}
	if strings.Count(fmt.Sprint(budget.kinds), string(StageCacheBody)) != 2 {
		t.Fatalf("expected two independent persistent bodies: %v", budget.kinds)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	budget.assertReleased(t)
}

func TestDirectStageFailedHeaderHoldsBodyAndCleanupRetries(t *testing.T) {
	budget := &featureBudget{limit: 3}
	c := directCache(t, t.TempDir(), budget)
	body := sealedPackage(t, c, "abc")
	delivery, err := body.OpenReader()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Store(directResource(body), directKey); !errors.Is(err, ErrStagingBudgetExceeded) {
		t.Fatalf("header stage should exhaust quota: %v", err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := delivery.Seek(0, io.SeekStart); err != nil || budget.used != 3 {
		t.Fatalf("lost delivery stage after header refusal: %v, held=%d", err, budget.used)
	}
	// Make deletion fail deterministically, including when running as root.
	path := body.data.path
	if err := os.Rename(path, path+"-retained"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("another file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := delivery.Close(); err == nil || budget.used != 3 {
		t.Fatalf("lost charge on failed removal: %v, held=%d", err, budget.used)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "another file" {
		t.Fatalf("unrelated stage removed: %q %v", got, err)
	}
	if err := os.Rename(path+"-retained", path); err != nil {
		t.Fatal(err)
	}
	if err := delivery.Close(); err != nil {
		t.Fatal(err)
	}
	budget.assertReleased(t)
}

func TestDirectStageHeaderRenameRollbackRetainsReaderCharge(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprintf("extra_reader=%t", extra), func(t *testing.T) {
			budget := &featureBudget{limit: 8192}
			c := directCache(t, t.TempDir(), budget)
			const value = "body still readable after rollback"
			body := sealedPackage(t, c, value)
			stagePath := body.data.path
			var last ReadSeekCloser = body
			if extra {
				r, err := body.OpenReader()
				if err != nil {
					t.Fatal(err)
				}
				last = r
			}
			t.Cleanup(func() { _ = last.Close() })
			key := hashKey(directKey)
			headerTarget := filepath.Join(c.diskRoot, headerPrefix, formatPrefix, key)
			if err := os.MkdirAll(headerTarget, 0700); err != nil {
				t.Fatal(err)
			}
			err := c.Store(directResource(body), directKey)
			var linkErr *os.LinkError
			if !errors.As(err, &linkErr) || linkErr.New != headerTarget {
				t.Fatalf("expected header rename failure, got %v", err)
			}
			bodyTarget := filepath.Join(c.diskRoot, bodyPrefix, formatPrefix, key)
			for _, path := range []string{stagePath, bodyTarget} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rollback left %q: %v", path, err)
				}
			}
			if stats := c.Stats(); stats.ItemCount != 0 {
				t.Fatalf("failed store admitted an entry: %+v", stats)
			}
			info, err := body.data.reader.Stat()
			if err != nil || !os.SameFile(info, body.data.identity) || info.Sys().(*syscall.Stat_t).Nlink != 0 {
				t.Fatalf("reader lost the unlinked body inode: %v, %v", info, err)
			}
			if extra {
				if err := body.Close(); err != nil {
					t.Fatal(err)
				}
			}
			data, err := io.ReadAll(last)
			if err != nil || string(data) != value || budget.used != int64(len(value)) {
				t.Fatalf("retained body=%q, charge=%d, err=%v", data, budget.used, err)
			}
			if err := os.WriteFile(stagePath, []byte("unrelated"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := last.Close(); err != nil {
				t.Fatal(err)
			}
			budget.assertReleased(t)
			data, err = os.ReadFile(stagePath)
			if err != nil || string(data) != "unrelated" {
				t.Fatalf("closing reader changed a reused staging name: %q, %v", data, err)
			}
		})
	}
}

func TestDirectStageUnavailable(t *testing.T) {
	dir := t.TempDir()
	config := func() *CacheConfig { return &CacheConfig{Integrity: IntegritySHA256, DirectStage: true} }
	for _, mode := range []string{"disabled", "no-integrity", "shared-root", "different-budget", "other-spool", "vfs"} {
		t.Run(mode, func(t *testing.T) {
			cfg, spool := config(), dir
			var budget StagingBudget
			switch mode {
			case "disabled":
				cfg.DirectStage = false
			case "no-integrity":
				cfg.Integrity = IntegrityDisabled
			case "shared-root":
				cfg.DisableStagingSweep = true
			case "different-budget":
				budget = &featureBudget{}
			case "other-spool":
				spool = t.TempDir()
			}
			var c ExtendedCache
			if mode == "vfs" {
				c = NewMemoryCacheWithConfig(cfg)
			} else {
				var err error
				c, err = NewDiskCacheWithConfig(dir, cfg)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer func() { _ = c.Close() }()
			if _, err := c.(DirectStageProvider).NewDirectStage(t.Context(), spool, StageHandlerBody, budget); !errors.Is(err, ErrDirectStageUnavailable) {
				t.Fatalf("should decline %s: %v", mode, err)
			}
		})
	}
}

// A bind mount under body/v1 may be on a different device even when the
// download and cache root strings match. Use an existing directory on a
// second device. No cache files are written there.
func TestDirectStageCrossVolume(t *testing.T) {
	dir := t.TempDir()
	root, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	var other string
	for _, p := range []string{"/dev/shm", "/", "/dev"} {
		if info, err := os.Stat(p); err == nil && !sameDirectStageVolume(root, info) {
			other = p
			break
		}
	}
	if other == "" {
		t.Skip("no second mounted filesystem")
	}
	c := directCache(t, dir, nil)
	if err = os.MkdirAll(filepath.Join(dir, bodyPrefix), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(other, filepath.Join(dir, bodyPrefix, formatPrefix)); err != nil {
		t.Fatal(err)
	}
	if _, err = c.NewDirectStage(t.Context(), dir, StageHandlerBody, nil); !errors.Is(err, ErrDirectStageUnavailable) {
		t.Fatalf("cross-volume stage: %v", err)
	}
}

// The header lease is released immediately after its rename.
type directCrashBudget struct{ checkpoint StageKind }
type directCrashLease struct{ kill bool }

func (b *directCrashBudget) NewLease(_ context.Context, k StageKind) (StagingLease, error) {
	return directCrashLease{kill: b.checkpoint == k}, nil
}
func (directCrashLease) Reserve(int64) error { return nil }
func (directCrashLease) Release(int64)       {}
func (l directCrashLease) Close() {
	if l.kill {
		killDirectStageProcess()
	}
}
func killDirectStageProcess() {
	p, err := os.FindProcess(os.Getpid())
	if err == nil {
		err = p.Kill()
	}
	if err != nil {
		panic(err)
	}
	// Kill requests signal delivery. Do not enter panic cleanup or resume a
	// rename while the kernel is still terminating this process.
	time.Sleep(5 * time.Second)
	panic("SIGKILL did not terminate child")
}

func TestDirectStageCrashRecovery(t *testing.T) {
	if phase := os.Getenv("HTTPCACHE_DIRECT_CRASH_PHASE"); phase != "" {
		dir := os.Getenv("HTTPCACHE_DIRECT_CRASH_ROOT")
		b := &directCrashBudget{}
		c := directCache(t, dir, b)
		if err := c.Store(storedResource("OLD!"), directKey); err != nil {
			t.Fatal(err)
		}
		if phase == "header-rename" {
			b.checkpoint = StageCacheHeader
		}
		w, err := c.NewDirectStage(t.Context(), dir, StageHandlerBody, b)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, "NE"); err != nil {
			t.Fatal(err)
		}
		if phase == "write" {
			killDirectStageProcess()
		}
		if _, err = io.WriteString(w, "W!"); err != nil {
			t.Fatal(err)
		}
		body, err := w.Seal()
		if err != nil {
			t.Fatal(err)
		}
		if phase == "seal" {
			killDirectStageProcess()
		}
		if phase == "body-rename" {
			// The body lease now survives this rename. Prepare the real pair
			// and stop after the first operation of commitStagedLocked.
			entry := &preparedCacheEntry{key: directKey, hashedKey: hashKey(directKey), storedAt: Clock()}
			files, err := c.prepareStoreEntries(t.Context(), directResource(body), []*preparedCacheEntry{entry})
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 2 || files[0] != entry.body || files[1] != entry.header {
				t.Fatal("expected staged body and header in commit order")
			}
			if err := files[0].publishFile(); err != nil {
				t.Fatal(err)
			}
			killDirectStageProcess()
		}
		if err = c.Store(directResource(body), directKey); err != nil {
			t.Fatal(err)
		}
		t.Fatal("crash checkpoint not reached")
	}
	for _, phase := range []string{"write", "seal", "body-rename", "header-rename"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirectStageCrashRecovery$")
			cmd.Env = append(os.Environ(), "HTTPCACHE_DIRECT_CRASH_PHASE="+phase, "HTTPCACHE_DIRECT_CRASH_ROOT="+dir)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("expected killed child: %v %s", err, out)
			}
			c := directCache(t, dir, nil)
			if phase == "body-rename" {
				if r, err := c.Retrieve(directKey); !errors.Is(err, ErrNotFoundInCache) {
					if r != nil {
						_ = r.Close()
					}
					t.Fatalf("mixed generation after body rename: %v", err)
				}
			} else {
				want := "OLD!"
				if phase == "header-rename" {
					want = "NEW!"
				}
				if got := readPackage(t, c, directKey); got != want {
					t.Fatalf("got %q want %q", got, want)
				}
			}
			if err := filepath.WalkDir(filepath.Join(dir, stagingPrefix), func(path string, e os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !e.IsDir() {
					return fmt.Errorf("orphaned stage %s", path)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
