//go:build darwin || linux

package httpcache

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type directoryTestBudget struct {
	featureBudget
	dir string
}

func (b *directoryTestBudget) NewLeaseInDirectory(ctx context.Context, kind StageKind, dir string) (StagingLease, error) {
	b.dir = dir
	return b.NewLease(ctx, kind)
}

func TestDirectStageBudgetGetsPhysicalDirectoryAndOriginalKind(t *testing.T) {
	root := t.TempDir()
	budget := &directoryTestBudget{featureBudget: featureBudget{limit: 4096}}
	c, err := NewDiskCacheWithConfig(root, &CacheConfig{Integrity: IntegritySHA256, DirectStage: true, StagingBudget: budget})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	const kind StageKind = "download-verification"
	if _, err := c.(DirectStageProvider).NewDirectStage(t.Context(), root, StageHandlerBuffer, budget); !errors.Is(err, ErrStagingBudgetExceeded) {
		t.Fatalf("disk file charged to an in-memory buffer: %v", err)
	}
	candidate, err := c.(DirectStageProvider).NewDirectStage(t.Context(), root, kind, budget)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = candidate.Close() }()
	names, err := os.ReadDir(budget.dir)
	if err != nil || len(names) != 1 {
		t.Fatalf("physical directory %q: entries %v, error %v", budget.dir, names, err)
	}
	if budget.dir == root || len(budget.kinds) != 1 || budget.kinds[0] != kind {
		t.Fatalf("unexpected lease directory %q, kinds %v", budget.dir, budget.kinds)
	}
}

func TestDirectStageRecoveryRespectsLiveWriter(t *testing.T) {
	const rootEnv = "HTTPCACHE_TEST_DIRECT_STAGE_WRITER_ROOT"
	if root := os.Getenv(rootEnv); root != "" {
		dir, guard, err := openDirectStageDir(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = guard.Close() }()
		if err := os.WriteFile(filepath.Join(dir, "body-in-progress"), []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Println("writer ready")
		// The parent keeps stdin open until it kills this process.
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		return
	}
	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDirectStageRecoveryRespectsLiveWriter$")
	cmd.Env = append(os.Environ(), rootEnv+"="+root)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	if ready, err := bufio.NewReader(out).ReadString('\n'); err != nil || ready != "writer ready\n" {
		t.Fatalf("writer startup: %q, %v", ready, err)
	}
	sweepDirectStageDir(root)
	body := filepath.Join(root, "direct", "body-in-progress")
	if _, err := os.Stat(body); err != nil {
		t.Fatalf("live stage removed: %v", err)
	}
	keep := filepath.Join(root, "direct", "unrelated")
	if err := os.WriteFile(keep, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("writer exited normally")
	}
	sweepDirectStageDir(root)
	sweepDirectStageDir(root)
	if _, err := os.Stat(body); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan after recovery: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("recovery removed unrelated file: %v", err)
	}
}

func TestDirectStageRecoveryRejectsLinkedDirectory(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	path := filepath.Join(elsewhere, "body-unrelated")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, "direct")); err != nil {
		t.Fatal(err)
	}
	if _, guard, err := openDirectStageDir(root); err == nil {
		_ = guard.Close()
		t.Fatal("accepted linked stage directory")
	}
	sweepDirectStageDir(root)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file in linked directory removed: %v", err)
	}
}
