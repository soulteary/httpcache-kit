package httpcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
)

// ErrDirectStageUnavailable means no response bytes have been consumed. The
// caller may use its normal spool. A staging budget refusal is returned separately.
var ErrDirectStageUnavailable = errors.New("direct response staging unavailable")

// DirectStageProvider is an optional capability of an exclusively owned native
// disk cache. A wrapper may forward it while retaining its ordinary StoreContext
// checks. spoolDir and budget must describe the caller's usual response spool.
type DirectStageProvider interface {
	NewDirectStage(ctx context.Context, spoolDir string, kind StageKind, budget StagingBudget) (*DirectStage, error)
}

func (c *cache) NewDirectStage(ctx context.Context, spoolDir string, kind StageKind, budget StagingBudget) (*DirectStage, error) {
	if !c.config.DirectStage || c.diskRoot == "" || c.config.DisableStagingSweep || c.config.Integrity != IntegritySHA256 {
		return nil, ErrDirectStageUnavailable
	}
	if kind == StageHandlerBuffer {
		return nil, errors.Join(ErrStagingBudgetExceeded, errors.New("memory buffer cannot own a disk staging file"))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Different quotas can have different owners, even on the same volume.
	// Fall back rather than moving a write to a different budget or spool.
	if (budget != nil && !reflect.ValueOf(budget).Comparable()) || budget != c.config.StagingBudget {
		return nil, ErrDirectStageUnavailable
	}
	if spoolDir == "" {
		spoolDir = os.TempDir()
	}
	abs, err := filepath.Abs(spoolDir)
	if err != nil || abs != c.diskRoot {
		return nil, ErrDirectStageUnavailable
	}
	dir, err := c.directStageDir()
	if err != nil {
		return nil, errors.Join(ErrDirectStageUnavailable, err)
	}
	dir, guard, err := openDirectStageDir(dir)
	if err != nil {
		return nil, errors.Join(ErrDirectStageUnavailable, err)
	}
	f, err := guard.create()
	if err != nil {
		return nil, errors.Join(ErrDirectStageUnavailable, err, guard.Close())
	}
	lease, err := newDirectStageLease(ctx, budget, kind, dir)
	if err != nil {
		return nil, errors.Join(err, guard.discard(f.Name(), f), f.Close(), guard.Close())
	}
	return &DirectStage{
		writer: stagingWriter{ctx: ctx, w: f, lease: lease},
		file:   f, hash: sha256.New(),
		data: &directBodyFile{owner: c, path: f.Name(), lease: lease, guard: guard, refs: 1},
	}, nil
}

// directStageDir checks the actual directories: children of a cache root can
// be independent mounts. An EXDEV at commit still fails the store safely.
func (c *cache) directStageDir() (string, error) {
	root, err := os.Stat(c.diskRoot)
	if err != nil {
		return "", err
	}
	for _, prefix := range []string{stagingPrefix, bodyPrefix, headerPrefix} {
		subdir := prefix + formatPrefix
		path := filepath.Join(c.diskRoot, subdir)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			if err := c.mkdirAll(subdir); err != nil {
				return "", err
			}
			info, err = os.Stat(path)
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || !sameDirectStageVolume(root, info) {
			return "", ErrDirectStageUnavailable
		}
	}
	return filepath.Join(c.diskRoot, stagingPrefix, formatPrefix), nil
}

// DirectStage is an owned, private response writer. A successful Seal transfers
// cleanup to its result. Close aborts an unfinished stage. Neither exposes a
// writable descriptor or a name that a caller can substitute for a cache file.
type DirectStage struct {
	mu             sync.Mutex
	writer         stagingWriter
	file           *os.File
	data           *directBodyFile
	hash           stageDigest
	size           int64
	failed         error
	closed, sealed bool
}

type stageDigest interface {
	io.Writer
	Sum([]byte) []byte
}

func (s *DirectStage) Write(p []byte) (int, error) {
	return s.write(p, nil)
}

func (s *DirectStage) write(p []byte, final FinalStagingLease) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	if s.failed != nil {
		return 0, s.failed
	}
	n, err := s.writer.write(p, final)
	if n > 0 {
		_, _ = s.hash.Write(p[:n])
		s.size += int64(n)
	}
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	s.failed = err
	return n, err
}

// Called before handing the stage to a transport, or under its lock at seal.
func (s *DirectStage) openReader() error {
	if s.data.reader != nil {
		return nil
	}
	f, err := s.data.guard.open(s.data.path, os.O_RDONLY)
	s.data.reader = f
	return err
}

// Seal closes the writer and returns a read-only snapshot of the same file.
// On error the caller still owns the stage and must Close it.
func (s *DirectStage) Seal() (*SealedBody, error) {
	return s.sealWithClose((*os.File).Close)
}

func (s *DirectStage) sealWithClose(closeWriter func(*os.File) error) (*SealedBody, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reader, err := s.sealLocked(closeWriter)
	if err != nil {
		return nil, err
	}
	s.data.digest = [sha256.Size]byte(s.hash.Sum(nil))
	return &SealedBody{sealedReader: reader}, nil
}

func (s *DirectStage) prepareSealLocked() (os.FileInfo, error) {
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.failed != nil {
		return nil, s.failed
	}
	if err := s.writer.ctx.Err(); err != nil {
		return nil, err
	}
	original, err := s.file.Stat()
	if err != nil {
		return nil, err
	}
	if err := s.openReader(); err != nil {
		return nil, err
	}
	info, err := s.data.reader.Stat()
	if err != nil || !os.SameFile(original, info) || !info.Mode().IsRegular() || info.Size() != s.size {
		return nil, errors.Join(errors.New("response staging file changed before seal"), err)
	}
	return info, nil
}

func (s *DirectStage) sealLocked(closeWriter func(*os.File) error) (*sealedReader, error) {
	info, err := s.prepareSealLocked()
	if err != nil {
		return nil, err
	}
	err = closeWriter(s.file)
	s.file = nil
	if err != nil {
		s.failed = err
		return nil, err
	}
	s.closed, s.sealed = true, true
	data := s.data
	data.identity, data.size = info, s.size
	return data.newReader(), nil
}

func (s *DirectStage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *DirectStage) closeLocked() error {
	if s.sealed {
		return nil
	}
	var err error
	if s.file != nil {
		// Cleanup must keep an original inode reference until unlink succeeds.
		if s.data.reader != nil {
			err = s.data.reader.Close()
		}
		s.data.reader = s.file
		s.file = nil
	}
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.data.refs--
	}
	return errors.Join(err, s.data.cleanupLocked())
}

// SealedBody is the primary read-only reference to a complete response file.
// A Resource carrying this body is still published through StoreContext.
type SealedBody struct{ *sealedReader }

// Size and SHA256 describe the bytes actually written to the file.
func (s *SealedBody) Size() int64 { return s.data.size }

// SHA256 returns the digest of the complete response body.
func (s *SealedBody) SHA256() [sha256.Size]byte { return s.data.digest }

func (s *SealedBody) responseSlot() *responseStageSlot { return s.data.slot }

// OpenReader returns an independently positioned reference for delivery. Each
// reader must be closed, including when its HTTP response is discarded.
func (s *SealedBody) OpenReader() (ReadSeekCloser, error) {
	d := s.data
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.closed.Load() {
		return nil, os.ErrClosed
	}
	d.refs++
	return d.newReader(), nil
}

type directBodyFile struct {
	owner    *cache
	slot     *responseStageSlot
	size     int64
	digest   [sha256.Size]byte
	identity os.FileInfo
	fence    *fixedStageFence

	mu        sync.Mutex
	path      string
	reader    *os.File
	lease     StagingLease
	tailLease StagingLease
	guard     *directStageDirectory
	refs      int // primary body, delivery readers, and any publishing transaction
	claimed   bool
}

func (d *directBodyFile) newReader() *sealedReader {
	return &sealedReader{section: io.NewSectionReader(d.reader, 0, d.size), data: d}
}

type sealedReader struct {
	section *io.SectionReader
	data    *directBodyFile
	closed  atomic.Bool
}

func (r *sealedReader) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, os.ErrClosed
	}
	return r.section.Read(p)
}

func (r *sealedReader) Seek(offset int64, whence int) (int64, error) {
	if r.closed.Load() {
		return 0, os.ErrClosed
	}
	return r.section.Seek(offset, whence)
}

func (r *sealedReader) Close() error {
	d := r.data
	d.mu.Lock()
	defer d.mu.Unlock()
	if !r.closed.Swap(true) {
		d.refs--
	}
	return d.cleanupLocked()
}

func (d *directBodyFile) releaseTailLocked() {
	closeStageLease(d.tailLease)
	d.tailLease = nil
}

func (d *directBodyFile) cleanupLocked() error {
	if d.refs != 0 {
		return nil
	}
	var err error
	d.releaseTailLocked()
	if d.path != "" {
		if err := d.guard.discard(d.path, d.reader); err != nil {
			return err
		}
	}
	if d.reader != nil {
		err = d.reader.Close()
		d.reader = nil
	}
	d.path = ""
	closeStageLease(d.lease)
	d.lease = nil
	if d.guard != nil {
		err = errors.Join(err, d.guard.Close())
		d.guard = nil
	}
	return err
}

func (d *directBodyFile) publish(source, target string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.guard.publish(source, target, d.identity); err != nil {
		return err
	}
	// The transaction now owns the target name. Readers still hold the same
	// inode, including if rollback later unlinks it after a header failure.
	d.path = ""
	return nil
}

func (s *SealedBody) claim(target string) (*stagedEntry, error) {
	d := s.data
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.closed.Load() || d.claimed {
		return nil, errors.New("sealed response is closed or already claimed")
	}
	info, err := os.Lstat(d.path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, d.identity) || info.Size() != d.size || !info.ModTime().Equal(d.identity.ModTime()) {
		return nil, errors.New("sealed response changed before publication")
	}
	d.refs++
	d.claimed = true
	return &stagedEntry{tmpPath: d.path, target: target, direct: d}, nil
}

// finish releases the transaction's reference. A complete commit converts
// the charge to persistent storage. On rollback the last reader releases it.
func (d *directBodyFile) finish(published bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if published {
		closeStageLease(d.lease)
		d.lease = nil
	}
	d.refs--
	if err := d.cleanupLocked(); err != nil {
		debugf("failed to clean up direct response stage: %v", err)
	}
}
