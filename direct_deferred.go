package httpcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"lukechampine.com/blake3/guts"
)

// DeferredStage is an opt-in response stage for bodies whose transport must
// finish before delivery, but has no externally specified pre-delivery digest.
// A content-addressed transport must continue using DirectStage.Seal.
type DeferredStage struct {
	stage      *DirectStage
	sourceWork chan []byte
	sourceDone chan struct{}
}

// DeferSHA256 transfers an unused response stage to a BLAKE3 source writer.
// A refusal leaves the original stage available. After transfer, Close on the
// original handle has no effect and its Write and Seal methods return an error.
func (s *DirectStage) DeferSHA256() (*DeferredStage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.failed != nil || s.size != 0 || s.data.slot == nil {
		return nil, ErrDirectStageUnavailable
	}
	if err := s.writer.ctx.Err(); err != nil {
		return nil, err
	}
	// Charge both additional raw block buffers: the BLAKE3 fragment and
	// SHA-256 replay fragment. The forwarded SHA and the two HTTP transfer
	// buffers replace the normal verified handler's existing buffers.
	lease, err := newStageLease(s.writer.ctx, s.data.slot.budget, StageHandlerBuffer)
	if err == nil && lease != nil {
		err = lease.Reserve(guts.BlockSize + sha256.BlockSize)
	}
	if err != nil {
		closeStageLease(lease)
		if e := s.writer.ctx.Err(); e != nil {
			return nil, e
		}
		return nil, errors.Join(ErrDirectStageUnavailable, err)
	}
	s.data.tailLease = lease
	next := &DirectStage{writer: s.writer, file: s.file, data: s.data, hash: new(stageFingerprint)}
	s.file = nil
	s.closed, s.sealed = true, true
	return &DeferredStage{stage: next}, nil
}

// Write borrows the input only until both the file write and the source
// fingerprint are complete. Short writes and errors invalidate the stage even
// if the worker already observed the unaccepted suffix.
func (s *DeferredStage) Write(p []byte) (int, error) {
	stage := s.stage
	stage.mu.Lock()
	defer stage.mu.Unlock()
	if stage.closed {
		return 0, os.ErrClosed
	}
	if stage.failed != nil {
		return 0, stage.failed
	}
	if len(p) >= 32<<10 && s.sourceWork == nil && acquirePendingWorker() {
		s.sourceWork = make(chan []byte)
		s.sourceDone = make(chan struct{})
		go func(work <-chan []byte, done chan<- struct{}, h stageDigest) {
			defer close(done)
			defer activePendingReaders.Add(-1)
			for b := range work {
				_, _ = h.Write(b)
				done <- struct{}{}
			}
		}(s.sourceWork, s.sourceDone, stage.hash)
	}
	if s.sourceWork != nil {
		s.sourceWork <- p
	}
	n, err := stage.writer.Write(p)
	if s.sourceWork != nil {
		<-s.sourceDone
	} else {
		_, _ = stage.hash.Write(p[:n])
	}
	stage.size += int64(n)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	stage.failed = err
	return n, err
}

func (s *DeferredStage) stopWorkerLocked() {
	if s.sourceWork != nil {
		close(s.sourceWork)
		<-s.sourceDone
		s.sourceWork = nil
	}
}

func (s *DeferredStage) Close() error {
	stage := s.stage
	stage.mu.Lock()
	defer stage.mu.Unlock()
	s.stopWorkerLocked()
	if fp, ok := stage.hash.(*stageFingerprint); ok {
		*fp = stageFingerprint{}
	}
	return stage.closeLocked()
}

// Seal closes the file writer. Its result can deliver a response, but cannot
// be passed to Store or converted to a published resource by the transport.
func (s *DeferredStage) Seal() (*PendingBody, error) {
	stage := s.stage
	stage.mu.Lock()
	defer stage.mu.Unlock()
	s.stopWorkerLocked()
	reader, err := stage.sealLocked()
	if err != nil {
		return nil, err
	}
	fp := stage.hash.(*stageFingerprint)
	expected := fp.digest()
	*fp = stageFingerprint{}
	stage.hash = nil
	return &PendingBody{ref: reader, source: expected, fp: fp}, nil
}

// PendingBody owns a closed response file until the handler has independently
// verified its source and final downstream representation. It is not a Reader.
type PendingBody struct {
	ref      *sealedReader
	source   [32]byte
	armed    atomic.Bool
	mu       sync.Mutex
	fp       *stageFingerprint
	delivery *pendingReader
}

func (p *PendingBody) responseSlot() *responseStageSlot { return p.ref.data.slot }
func (p *PendingBody) Close() error                     { return p.ref.Close() }

// OpenReader opens the single sequential delivery stream. The response must
// close it even when a redirect or response replacement discards the stream.
func (p *PendingBody) OpenReader() (io.ReadCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.delivery != nil {
		return nil, errors.New("pending response already has a delivery reader")
	}
	d := p.ref.data
	d.mu.Lock()
	defer d.mu.Unlock()
	if p.ref.closed.Load() {
		return nil, os.ErrClosed
	}
	d.refs++
	r := &pendingReader{pending: p, file: d.newReader(), fileSHA: sha256.New(), fileFP: p.fp}
	p.fp = nil
	p.delivery = r
	return r, nil
}

// OfferPendingResponseStage transfers ownership of the primary pending body on
// success. The transport retains ownership of the independent delivery reader.
func OfferPendingResponseStage(ctx context.Context, res *http.Response, body *PendingBody) bool {
	if body == nil || body.ref == nil {
		return false
	}
	return offerStage(ctx, res, body)
}

var activePendingReaders atomic.Int64

func acquirePendingWorker() bool {
	for {
		n := activePendingReaders.Load()
		if n >= int64(runtime.GOMAXPROCS(0)) {
			return false
		}
		if activePendingReaders.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

type pendingReader struct {
	pending *PendingBody
	file    *sealedReader

	mu              sync.Mutex
	started, closed bool
	pipe            *io.PipeReader
	done            chan struct{}

	readMu  sync.Mutex
	fileFP  *stageFingerprint
	fileSHA hash.Hash
	n       int64
	fileSum [32]byte
	valid   bool
}

func (r *pendingReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, os.ErrClosed
	}
	if !r.started && r.pending.armed.Load() {
		r.started = true
		if acquirePendingWorker() {
			pr, pw := io.Pipe()
			r.pipe, r.done = pr, make(chan struct{})
			go r.pump(pw)
		}
	}
	pr := r.pipe
	r.mu.Unlock()
	if pr != nil {
		return pr.Read(p)
	}
	return r.readFile(p)
}

// The 32 KiB transfer buffer takes the place of the handler's ordinary copy
// buffer. The downstream writer digests its existing network buffer directly.
// The unbuffered pipe permits verification of at most one block ahead.
func (r *pendingReader) pump(w *io.PipeWriter) {
	defer close(r.done)
	defer activePendingReaders.Add(-1)
	var buf [32 << 10]byte
	for {
		n, err := r.readFile(buf[:])
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				_ = w.CloseWithError(werr)
				return
			}
		}
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			_ = w.CloseWithError(err)
			return
		}
	}
}

func (r *pendingReader) readFile(p []byte) (int, error) {
	r.readMu.Lock()
	defer r.readMu.Unlock()
	if r.file.closed.Load() {
		return 0, os.ErrClosed
	}
	n, err := r.file.Read(p)
	if r.fileFP != nil {
		_, _ = r.fileFP.Write(p[:n])
		_, _ = r.fileSHA.Write(p[:n])
		r.n += int64(n)
		if r.n == r.file.data.size && (err == nil || err == io.EOF) {
			r.valid = r.fileFP.digest() == r.pending.source
			r.fileSHA.Sum(r.fileSum[:0])
			r.clearFingerprint()
		}
	}
	return n, err
}

func (r *pendingReader) clearFingerprint() {
	if r.fileFP != nil {
		*r.fileFP = stageFingerprint{}
		r.fileFP = nil
		r.fileSHA = nil
		r.file.data.mu.Lock()
		r.file.data.releaseTailLocked()
		r.file.data.mu.Unlock()
	}
}

func (r *pendingReader) Close() error {
	r.mu.Lock()
	r.closed = true
	pr, done := r.pipe, r.done
	r.mu.Unlock()
	if pr != nil {
		_ = pr.Close()
		<-done
	}
	r.readMu.Lock()
	defer r.readMu.Unlock()
	// Empty entities may be delivered without even a single call to Read.
	if r.file.data.size == 0 && r.fileFP != nil {
		r.valid = r.fileFP.digest() == r.pending.source
		r.fileSHA.Sum(r.fileSum[:0])
	}
	r.clearFingerprint()
	return r.file.Close()
}

type forwardedDigest struct {
	hash hash.Hash
	n    int64
}

func capturePendingResponse(ctx context.Context, rw *responseStreamer, res *Resource, source io.Reader, body *PendingBody) (ReadSeekCloser, error) {
	defer func() {
		if err := body.Close(); err != nil {
			debugf("failed to release pending response stage: %v", err)
		}
	}()
	// Writes bypass the original capture pipe. Its EOF still synchronizes the
	// final client Write with the handler, including short-write failures.
	var marker [1]byte
	n, err := source.Read(marker[:])
	body.mu.Lock()
	reader := body.delivery
	body.mu.Unlock()
	if reader == nil {
		return nil, errors.New("pending response had no delivery reader")
	}
	// A replacement can stop using a reader without draining it. Interrupt
	// its producer before inspecting the finished proof.
	if closeErr := reader.Close(); closeErr != nil {
		return nil, closeErr
	}
	if err != io.EOF || n != 0 {
		return nil, errors.New("incomplete deferred response delivery")
	}
	out := rw.pendingOutput
	if err = rw.completeResponse(res, out.n); err != nil {
		return nil, err
	}
	reader.readMu.Lock()
	defer reader.readMu.Unlock()
	sum := [32]byte(out.hash.Sum(nil))
	if !reader.valid || reader.n != body.ref.data.size || reader.n != out.n || reader.fileSum != sum {
		return nil, errors.New("deferred response failed source or forwarded digest verification")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d := body.ref.data
	d.mu.Lock()
	defer d.mu.Unlock()
	if body.ref.closed.Load() {
		return nil, os.ErrClosed
	}
	// File identity is pinned. Recheck the sealed extent and generation:
	// delivery may have completed before the final writer returned.
	info, err := d.reader.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != d.size || !info.ModTime().Equal(d.identity.ModTime()) {
		return nil, errors.New("deferred response file changed after sealing")
	}
	d.digest = sum
	d.refs++
	return &SealedBody{sealedReader: d.newReader()}, nil
}
