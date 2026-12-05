package httpcache

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"sync"
)

// snapshotPool bounds the capacity of buffers held by readers and by the pool.
// A bounded number of reusable buffers per size class avoids retaining
// thousands of tiny, idle allocations. Admission never waits for a response
// to finish.
type snapshotPool struct {
	maxBytes, budget int64

	mu                     sync.Mutex
	activeBytes, idleBytes int64
	idle                   [][][]byte
	closed                 bool
}

func (p *snapshotPool) acquire(size int64) []byte {
	if size <= 0 || size > p.maxBytes || size > p.budget || size > math.MaxInt {
		return nil
	}
	class := bits.Len(uint(size - 1))
	capacity := min(p.maxBytes, p.budget, int64(math.MaxInt))
	if class < 63 {
		capacity = min(capacity, int64(1)<<class)
	}

	p.mu.Lock()
	if p.closed || capacity > p.budget-p.activeBytes {
		p.mu.Unlock()
		return nil
	}
	p.activeBytes += capacity
	if len(p.idle) > class && len(p.idle[class]) > 0 {
		bucket := p.idle[class]
		last := len(bucket) - 1
		buf := bucket[last]
		bucket[last] = nil
		p.idle[class] = bucket[:last]
		p.idleBytes -= capacity
		p.mu.Unlock()
		return buf[:size]
	}
	// Reclaim idle classes to make room for this reservation. Active bytes
	// were admitted above, so dropping idle buffers is always sufficient.
	for i := len(p.idle) - 1; p.idleBytes > p.budget-p.activeBytes; i-- {
		bucket := p.idle[i]
		for len(bucket) > 0 && p.idleBytes > p.budget-p.activeBytes {
			last := len(bucket) - 1
			p.idleBytes -= int64(cap(bucket[last]))
			bucket[last] = nil
			bucket = bucket[:last]
		}
		p.idle[i] = bucket
	}
	p.mu.Unlock()
	return make([]byte, size, capacity)
}

func (p *snapshotPool) release(buf []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := int64(cap(buf))
	p.activeBytes -= n
	class := bits.Len(uint(n - 1))
	const maxIdlePerClass = 32
	if p.closed {
		return
	}
	if p.idle == nil {
		p.idle = make([][][]byte, bits.UintSize)
	}
	if len(p.idle[class]) < maxIdlePerClass {
		p.idle[class] = append(p.idle[class], buf[:0])
		p.idleBytes += n
	}
}

func (p *snapshotPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.idle = nil
	p.idleBytes = 0
}

// The same bytes that passed verification supply all reads and seeks. Close
// detaches the reader before returning its buffer to another request.
type snapshotBody struct {
	mu     sync.Mutex
	pool   *snapshotPool
	buf    []byte
	reader bytes.Reader
}

func (b *snapshotBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf == nil {
		return 0, os.ErrClosed
	}
	return b.reader.Read(p)
}

func (b *snapshotBody) Seek(offset int64, whence int) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf == nil {
		return 0, os.ErrClosed
	}
	return b.reader.Seek(offset, whence)
}

func (b *snapshotBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf != nil {
		b.reader.Reset(nil)
		b.pool.release(b.buf)
		b.buf = nil
	}
	return nil
}

func (c *cache) verifyRetrievedBody(body ReadSeekCloser, meta *integrityRecord, snapshot bool) error {
	// Only native disk resources retain their header descriptor. The ordinary
	// verification path keeps its original seekable reader and I/O behavior.
	retained, native := body.(*headerRetainingBody)
	if !snapshot || !native {
		return verifyStoredBody(body, meta, meta.fingerprint)
	}
	buf := c.snapshots.acquire(meta.Size)
	if buf == nil {
		return verifyStoredBody(body, meta, meta.fingerprint)
	}
	if err := readSnapshot(retained, buf, meta); err != nil {
		c.snapshots.release(buf)
		return err
	}
	b := &snapshotBody{pool: &c.snapshots, buf: buf}
	b.reader.Reset(buf)
	source := retained.ReadSeekCloser
	retained.ReadSeekCloser = b
	return source.Close()
}

// A short or appended file is corrupt even when all bytes fitting in buf
// match the digest. Keep non-EOF I/O errors distinct from integrity misses.
func readSnapshot(body io.Reader, buf []byte, meta *integrityRecord) error {
	remaining := buf
	var end [1]byte
	for {
		dst := remaining
		if len(dst) == 0 {
			dst = end[:]
		}
		n, err := body.Read(dst)
		if err != nil && err != io.EOF {
			return fmt.Errorf("read cached body for integrity verification: %w", err)
		}
		if n > len(remaining) {
			break
		}
		remaining = remaining[n:]
		if err == io.EOF {
			if len(remaining) == 0 && sha256Text(buf) == meta.BodySHA256 {
				return nil
			}
			break
		}
	}
	return &corruptEntryError{fingerprint: meta.fingerprint, reason: "body checksum or size mismatch"}
}
