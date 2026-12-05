//go:build linux || darwin

package httpcache

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// replaceStageDir leaves an unrelated, equal-length file under the original
// pathname. The download still owns the file in the displaced directory.
func replaceStageDir(t *testing.T, path string) string {
	t.Helper()
	dir := filepath.Dir(path)
	displaced := dir + "-displaced"
	if err := os.Rename(dir, displaced); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(displaced, filepath.Base(path))
}

func assertStageAnchorResult(t *testing.T, original, replacement string) {
	t.Helper()
	if _, err := os.Stat(original); !os.IsNotExist(err) {
		t.Fatalf("original stage still present: %v", err)
	}
	if got, err := os.ReadFile(replacement); err != nil || string(got) != "other" {
		t.Fatalf("unrelated file changed: %q, %v", got, err)
	}
}

func TestDirectStageAnchorsSealAndCleanupAcrossDirectoryReplacement(t *testing.T) {
	c := directCache(t, t.TempDir(), nil)
	stage, err := c.NewDirectStage(t.Context(), c.diskRoot, StageHandlerBody, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.Close() }()
	if _, err := io.WriteString(stage, "valid"); err != nil {
		t.Fatal(err)
	}
	replacement := stage.data.path
	original := replaceStageDir(t, replacement)
	// The cache can stop before the last owner has verified and released a
	// file. Its private directory descriptor still belongs to the stage.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := stage.Seal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	if err != nil || string(got) != "valid" {
		t.Fatalf("read wrong file: %q, %v", got, err)
	}
	if err = c.Store(directResource(body), directKey); err == nil {
		t.Fatal("claimed displaced stage through unrelated pathname")
	}
	if err = body.Close(); err != nil {
		t.Fatal(err)
	}
	assertStageAnchorResult(t, original, replacement)
}

type stageDirectorySwapBudget struct {
	featureBudget
	afterClaim func()
}

func (b *stageDirectorySwapBudget) NewLease(ctx context.Context, kind StageKind) (StagingLease, error) {
	// Store has checked the source inode and claimed the sealed file before
	// preparing its header. Move the directory just before the two renames.
	if kind == StageCacheHeader && b.afterClaim != nil {
		b.afterClaim()
	}
	return b.featureBudget.NewLease(ctx, kind)
}

func TestDirectStagePublishesClaimedFileAcrossDirectoryReplacement(t *testing.T) {
	b := &stageDirectorySwapBudget{featureBudget: featureBudget{limit: 8192}}
	c := directCache(t, t.TempDir(), b)
	body := sealedPackage(t, c, "valid")
	replacement := body.data.path
	var original string
	b.afterClaim = func() { original = replaceStageDir(t, replacement) }
	if err := c.Store(directResource(body), directKey); err != nil {
		t.Fatal(err)
	}
	if got := readPackage(t, c, directKey); got != "valid" {
		t.Fatalf("published %q", got)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	b.assertReleased(t)
	assertStageAnchorResult(t, original, replacement)
}

func TestDirectStageRejectsFileReplacedAfterClaim(t *testing.T) {
	b := &stageDirectorySwapBudget{featureBudget: featureBudget{limit: 8192}}
	c := directCache(t, t.TempDir(), b)
	if err := c.Store(storedResource("old"), directKey); err != nil {
		t.Fatal(err)
	}
	body := sealedPackage(t, c, "valid")
	path := body.data.path
	b.afterClaim = func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Store(directResource(body), directKey); err == nil {
		t.Fatal("published unrelated inode")
	}
	if got := readPackage(t, c, directKey); got != "old" {
		t.Fatalf("old entry lost: %q", got)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "other" {
		t.Fatalf("unrelated stage removed: %q %v", got, err)
	}
	b.assertReleased(t)
}
