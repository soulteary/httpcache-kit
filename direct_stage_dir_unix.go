//go:build darwin || linux

package httpcache

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// A stage holds a shared flock until its pathname has been published or
// discarded. Recovery takes an exclusive flock on the same directory before
// listing names. Leaving the directory in place keeps its lock inode stable.
func openDirectStageDir(stagingDir string) (string, io.Closer, error) {
	dir := filepath.Join(stagingDir, "direct")
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", nil, err
	}
	f, err := lockDirectStageDir(dir, syscall.LOCK_SH)
	if err != nil {
		return "", nil, err
	}
	parent, err := os.Stat(stagingDir)
	if err == nil {
		var child os.FileInfo
		child, err = f.Stat()
		if err == nil && !sameDirectStageVolume(parent, child) {
			err = ErrDirectStageUnavailable
		}
	}
	if err != nil {
		_ = f.Close()
		return "", nil, err
	}
	return dir, f, nil
}

func lockDirectStageDir(dir string, mode int) (*os.File, error) {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), dir)
	info, err := f.Stat()
	if err == nil && (info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid())) {
		err = os.ErrPermission
	}
	if err == nil {
		err = syscall.Flock(fd, mode|syscall.LOCK_NB)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func sweepDirectStageDir(stagingDir string) {
	dir := filepath.Join(stagingDir, "direct")
	f, err := lockDirectStageDir(dir, syscall.LOCK_EX)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "body-") {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				debugf("failed to clean direct cache stage %s: %v", entry.Name(), err)
			}
		}
	}
}
