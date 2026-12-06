//go:build darwin || linux

package httpcache

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFixedCloseCrashAfterHTTPCompletion(t *testing.T) {
	if dir := os.Getenv("HTTPCACHE_FIXED_CLOSE_CRASH_ROOT"); dir != "" {
		crashPendingFixedClose(t, dir, os.Getenv("HTTPCACHE_FIXED_CLOSE_CRASH_PHASE"), os.Getenv("HTTPCACHE_FIXED_CLOSE_SEED") == "old")
		return
	}
	for _, phase := range []string{"before-close", "after-close"} {
		for _, seed := range []string{"cold", "old"} {
			t.Run(phase+"/"+seed, func(t *testing.T) {
				dir := t.TempDir()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFixedCloseCrashAfterHTTPCompletion$")
				cmd.Env = append(os.Environ(), "HTTPCACHE_FIXED_CLOSE_CRASH_ROOT="+dir, "HTTPCACHE_FIXED_CLOSE_CRASH_PHASE="+phase, "HTTPCACHE_FIXED_CLOSE_SEED="+seed)
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if ctx.Err() != nil || !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("child did not reach its crash point: %v %s", err, out)
				}
				want := "REFETCHED"
				if seed == "old" {
					want = "OLD"
				}
				for restart := 1; restart <= 2; restart++ {
					b := &featureBudget{limit: 1 << 20}
					c := directCache(t, dir, b)
					if err := filepath.WalkDir(filepath.Join(dir, stagingPrefix), func(path string, entry os.DirEntry, err error) error {
						if err == nil && !entry.IsDir() {
							return fmt.Errorf("abandoned stage %s", path)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					o := &fixedCloseOrigin{body: "REFETCHED"}
					h := NewHandlerWithOptions(c, o, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, TempDir: dir, StagingBudget: b})
					dst := httptest.NewRecorder()
					h.ServeHTTP(dst, httptest.NewRequest(http.MethodGet, "/object", nil))
					h.writes.Wait()
					label, calls := "HIT", int32(0)
					if seed == "cold" && restart == 1 {
						label, calls = "MISS", 1
					}
					if dst.Body.String() != want || o.calls.Load() != calls || dst.Header().Get(CacheHeader) != label {
						t.Fatalf("restart %d: %q, upstream calls %d, %s", restart, dst.Body.String(), o.calls.Load(), dst.Header().Get(CacheHeader))
					}
					b.assertReleased(t)
					if err := c.Close(); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func crashPendingFixedClose(t *testing.T, dir, phase string, seed bool) {
	t.Helper()
	b := &featureBudget{limit: 1 << 20}
	c := directCache(t, dir, b)
	if seed {
		seedHandler := NewHandlerWithOptions(c, &fixedCloseOrigin{body: "OLD"}, &HandlerOptions{DirectStage: true, TempDir: dir, StagingBudget: b})
		fetchFixedRecorder(seedHandler, "/object")
		seedHandler.writes.Wait()
		if warm := fetchFixedRecorder(seedHandler, "/object"); warm.Header().Get(CacheHeader) != "HIT" || warm.Body.String() != "OLD" {
			t.Fatalf("seed is not a fresh cache hit: %v %q", warm.Header(), warm.Body.String())
		}
	}
	h := NewHandlerWithOptions(c, &fixedCloseOrigin{body: "PENDING BODY"}, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, TempDir: dir, StagingBudget: b})
	checkpoint := make(chan struct{})
	resume := make(chan struct{})
	h.closeFixedStage = func(f *os.File) error {
		if phase == "after-close" {
			if err := f.Close(); err != nil {
				return err
			}
		}
		close(checkpoint)
		<-resume
		if phase == "before-close" {
			return f.Close()
		}
		return nil
	}
	// Invoke the fill even for the seeded key so the previous valid generation
	// exists on disk throughout the interrupted replacement.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := newCacheRequest(r)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		h.passUpstream(w, req, nil)
	}))
	defer func() { close(resume); s.Close(); h.writes.Wait() }()
	res := dialFixedWire(t, s).get(t, "/object")
	if err := readFixedBody(res, "PENDING BODY"); err != nil {
		t.Fatal(err)
	}
	if res.Trailer.Get(CacheStagingHeader) != "PENDING" {
		t.Fatalf("got trailer %v", res.Trailer)
	}
	select {
	case <-checkpoint:
	case <-time.After(5 * time.Second):
		t.Fatal("did not reach writer-close checkpoint")
	}
	killDirectStageProcess()
}
