package httpcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/http/httputil"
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
	stage *DirectStage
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

// Write records the fingerprint of bytes successfully written to the stage.
func (s *DeferredStage) Write(p []byte) (int, error) { return s.stage.Write(p) }

func (s *DeferredStage) Close() error {
	stage := s.stage
	stage.mu.Lock()
	defer stage.mu.Unlock()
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
	reader, err := stage.sealLocked((*os.File).Close)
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
	return p.OpenReaderWithBufferPool(nil)
}

// OpenReaderWithBufferPool uses an existing HTTP transfer buffer to overlap
// file verification and delivery. The pool must be concurrency safe and
// nonblocking; Get returns nil when no buffer is available. In that case the
// reader verifies synchronously using the caller's slice. A nil pool selects
// the same bounded 32 KiB copy path as OpenReader.
func (p *PendingBody) OpenReaderWithBufferPool(pool httputil.BufferPool) (io.ReadCloser, error) {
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
	r := &pendingReader{pending: p, pool: pool, file: d.newReader(), fileSHA: sha256.New(), fileFP: p.fp}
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

var activeVerificationWorkers atomic.Int64

func acquireVerificationWorkers(count int64) bool {
	for {
		n := activeVerificationWorkers.Load()
		if n+count > int64(runtime.GOMAXPROCS(0)) {
			return false
		}
		if activeVerificationWorkers.CompareAndSwap(n, n+count) {
			return true
		}
	}
}

type pendingReader struct {
	pending *PendingBody
	file    *sealedReader
	pool    httputil.BufferPool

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
		r.startPump()
	}
	pr := r.pipe
	r.mu.Unlock()
	if pr != nil {
		return pr.Read(p)
	}
	return r.readFile(p)
}

// Called under mu after the handler selects this delivery. Without a pool,
// the transfer buffer replaces the handler's ordinary 32 KiB copy buffer.
func (r *pendingReader) startPump() {
	if !acquireVerificationWorkers(1) {
		return
	}
	var buf []byte
	if r.pool == nil {
		buf = make([]byte, 32<<10)
	} else {
		buf = r.pool.Get()
		if len(buf) == 0 {
			if buf != nil {
				r.pool.Put(buf)
			}
			activeVerificationWorkers.Add(-1)
			return
		}
	}
	pr, pw := io.Pipe()
	r.pipe, r.done = pr, make(chan struct{})
	go r.pump(pw, buf)
}

// The unbuffered pipe permits at most one block of read-ahead. Return the
// pool's exact buffer on every exit before releasing waiters in Close.
func (r *pendingReader) pump(w *io.PipeWriter, buf []byte) {
	defer close(r.done)
	defer activeVerificationWorkers.Add(-1)
	if r.pool != nil {
		defer r.pool.Put(buf)
	}
	for {
		n, err := r.readFile(buf)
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
