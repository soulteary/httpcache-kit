//go:build darwin || linux

package httpcache

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// A stage holds a shared flock until its pathname has been published or
// discarded. Recovery takes an exclusive flock on the same directory before
// listing names. Leaving the directory in place keeps its lock inode stable.
func openDirectStageDir(stagingDir string) (string, *directStageDirectory, error) {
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
	return dir, &directStageDirectory{f}, nil
}

// Operate relative to the very directory holding the recovery lock. A
// directory replacement during download must never redirect cleanup or
// publication to an unrelated file with the same basename.
type directStageDirectory struct{ *os.File }

func (d *directStageDirectory) create() (*os.File, error) {
	return d.open("body-"+rand.Text(), unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
}

func (d *directStageDirectory) open(name string, flags int) (*os.File, error) {
	name = filepath.Base(name)
	fd, err := unix.Openat(int(d.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	runtime.KeepAlive(d)
	path := filepath.Join(d.Name(), name)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func (d *directStageDirectory) remove(path string) error {
	err := unix.Unlinkat(int(d.Fd()), filepath.Base(path), 0)
	runtime.KeepAlive(d)
	if err != nil {
		return &os.PathError{Op: "unlinkat", Path: path, Err: err}
	}
	return nil
}

func (d *directStageDirectory) checkFile(path string, info os.FileInfo) error {
	var entry unix.Stat_t
	err := unix.Fstatat(int(d.Fd()), filepath.Base(path), &entry, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(d)
	if err != nil {
		return &os.PathError{Op: "fstatat", Path: path, Err: err}
	}
	want := info.Sys().(*syscall.Stat_t)
	if entry.Dev != want.Dev || entry.Ino != want.Ino || entry.Size != info.Size() || entry.Nlink != 1 || entry.Mtim.Nano() != info.ModTime().UnixNano() {
		return errors.New("direct stage directory entry changed")
	}
	return nil
}

func (d *directStageDirectory) discard(path string, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Nlink == 0 {
		return nil
	}
	if err = d.checkFile(path, info); err != nil {
		return err
	}
	return d.remove(path)
}

func (d *directStageDirectory) publish(source, target string, info os.FileInfo) error {
	if err := d.checkFile(source, info); err != nil {
		return err
	}
	err := unix.Renameat(int(d.Fd()), filepath.Base(source), unix.AT_FDCWD, target)
	runtime.KeepAlive(d)
	if err != nil {
		return &os.LinkError{Op: "renameat", Old: source, New: target, Err: err}
	}
	return nil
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
	d := directStageDirectory{f}
	entries, err := f.ReadDir(-1)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "body-") {
			if err := d.remove(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				debugf("failed to clean direct cache stage %s: %v", entry.Name(), err)
			}
		}
	}
}
