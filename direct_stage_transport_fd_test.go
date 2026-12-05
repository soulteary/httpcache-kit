//go:build linux || darwin

package httpcache

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

type descriptorTestBudget struct {
	*featureBudget
	afterAdmission func()
}

func (b *descriptorTestBudget) NewLease(ctx context.Context, kind StageKind) (StagingLease, error) {
	lease, err := b.featureBudget.NewLease(ctx, kind)
	if err == nil && b.afterAdmission != nil {
		b.afterAdmission()
	}
	return lease, err
}

func exhaustDescriptors(t *testing.T) {
	t.Helper()
	var previous syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &previous); err != nil {
		t.Fatal(err)
	}
	limit := previous
	limit.Cur = min(limit.Cur, 64)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	var files []*os.File
	t.Cleanup(func() {
		for _, f := range files {
			_ = f.Close()
		}
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &previous); err != nil {
			t.Error(err)
		}
	})
	for {
		f, err := os.Open(os.DevNull)
		if errors.Is(err, syscall.EMFILE) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
}

func TestResponseStageDescriptorExhaustion(t *testing.T) {
	const child = "HTTPCACHE_TEST_RESPONSE_STAGE_FDS"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestResponseStageDescriptorExhaustion$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("descriptor-limited child: %v\n%s", err, out)
		}
		return
	}
	const payload = "verified response"
	for _, timing := range []string{"before-body", "during-body"} {
		t.Run(timing, func(t *testing.T) {
			budget := &descriptorTestBudget{featureBudget: &featureBudget{limit: 1 << 20}}
			c := directCache(t, t.TempDir(), budget)
			slot := &responseStageSlot{provider: c, budget: budget}
			ctx := context.WithValue(t.Context(), responseStageKey{}, slot)
			if timing == "before-body" {
				// The directory and writer are open. Exhaust just before the
				// transport requests the read-only delivery descriptor.
				budget.afterAdmission = func() { exhaustDescriptors(t) }
			}
			stage, err := NewResponseStage(ctx, c.diskRoot, StageKind("verify"))
			if timing == "before-body" {
				if !errors.Is(err, ErrDirectStageUnavailable) || !errors.Is(err, syscall.EMFILE) || stage != nil {
					t.Fatalf("want fallback before verification starts, got stage=%v err=%v", stage != nil, err)
				}
				budget.assertReleased(t)
				spool, err := os.CreateTemp(c.diskRoot, "fallback-*")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = spool.Close() }()
				if n, err := io.Copy(spool, strings.NewReader(payload)); err != nil || n != int64(len(payload)) {
					t.Fatalf("ordinary spool: %d bytes, %v", n, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stage.Close() }()
			exhaustDescriptors(t)
			if _, err := io.WriteString(stage, payload); err != nil {
				t.Fatal(err)
			}
			body, err := stage.Seal()
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(body)
			if err != nil || string(got) != payload {
				t.Fatalf("sealed response: %q, %v", got, err)
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			budget.assertReleased(t)
		})
	}
}

func TestResponseStageAbortClosesDeliveryDescriptorOnCleanupFailure(t *testing.T) {
	budget := &featureBudget{limit: 8}
	c := directCache(t, t.TempDir(), budget)
	ctx := context.WithValue(t.Context(), responseStageKey{}, &responseStageSlot{provider: c, budget: budget})
	stage, err := NewResponseStage(ctx, c.diskRoot, StageKind("verify"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.Close() }()
	reader, path := stage.data.reader, stage.data.path
	if _, err := io.WriteString(stage, "data"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := stage.Close(); err == nil {
		t.Fatal("aborting a still-linked file released its lease")
	}
	if _, err := reader.Stat(); !errors.Is(err, os.ErrClosed) || budget.used != 4 || budget.active != 1 {
		t.Fatalf("abort reader=%v, used=%d active=%d", err, budget.used, budget.active)
	}
	if err := os.Rename(path+".moved", path); err != nil {
		t.Fatal(err)
	}
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	budget.assertReleased(t)
}
