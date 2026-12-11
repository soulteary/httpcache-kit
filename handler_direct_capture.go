package httpcache

import (
	"errors"
	"io"
	"net/http"
)

const (
	captureChunkSize = 64 << 10
	captureBuffers   = 2
	captureCapacity  = captureBuffers * captureChunkSize
)

// The upstream goroutine owns a capture until it closes the response pipe.
// The handler then finishes queued writes before reporting staging admission.
type directResponseCapture struct {
	stage      *DirectStage
	budget     StagingBudget
	fixed      bool // The transport selected the original fixed-length response.
	expected   int64
	received   int64
	flushFirst bool
	skipGroups bool
	groups     *captureGroups
	err        error
	frozen     *fixedStageFile
}

// Flush the beginning of a large write before the rest can block on the client.
func (c *directResponseCapture) writeClient(w http.ResponseWriter, b []byte) (int, error) {
	if !c.flushFirst || len(b) == 0 {
		return w.Write(b)
	}
	c.flushFirst = false
	first := min(len(b), 4<<10)
	n, err := w.Write(b[:first])
	if n != first && err == nil {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = http.NewResponseController(w).Flush()
	}
	if err != nil || n == len(b) {
		return n, err
	}
	m, err := w.Write(b[n:])
	return n + m, err
}

func (c *directResponseCapture) append(b []byte) {
	if c.err != nil || len(b) == 0 {
		return
	}
	// Deliver and write the first chunk before doing any extra work. Also use
	// the caller's own buffer for the tail: a known body of N bytes must fit
	// with N bytes of temporary quota, including any grouped writes.
	// A network write of at least half a capture chunk already amortizes
	// the file write. Avoid copying subsequent large writes into the
	// capture queue and handing each one to two additional goroutines.
	if len(b) >= captureChunkSize/2 {
		c.skipGroups = true
	}
	var grouped bool
	if !c.skipGroups && c.received > 0 && c.expected >= 4*captureCapacity &&
		int64(len(b)) <= c.expected-c.received-captureCapacity {
		grouped = true
	}
	if grouped && c.groups == nil {
		c.groups = newCaptureGroups(c.stage, c.budget)
		if c.groups == nil {
			// Optional memory was not admitted. Stream the entire remainder
			// directly, without retrying a buffer reservation on each chunk.
			c.skipGroups = true
		}
	}
	if !grouped && c.groups != nil {
		c.err = c.groups.close(true)
		c.groups = nil
	}
	if c.err != nil {
		return
	}
	if c.groups != nil {
		c.err = c.groups.append(b)
	} else {
		var final FinalStagingLease
		if c.fixed && c.received > 0 && int64(len(b)) == c.expected-c.received {
			final, _ = c.stage.writer.lease.(FinalStagingLease)
		}
		_, c.err = c.stage.write(b, final)
	}
	c.received += int64(len(b))
}

func (c *directResponseCapture) finish(h *Handler, rw *responseStreamer, res *Resource, pipe io.Reader, key Key) (ReadSeekCloser, error) {
	// The upstream writer sends this capture bytes directly; EOF still
	// synchronizes both goroutines and propagates stream/connection failures.
	_, err := io.Copy(io.Discard, pipe)
	if err == nil {
		err = rw.completeResponse(res, c.received)
	}
	err = errors.Join(err, c.err)
	if c.groups != nil {
		err = errors.Join(err, c.groups.close(err == nil))
	}
	if err != nil {
		return nil, errors.Join(err, c.stage.Close())
	}
	if c.fixed && h.beginFixedClose() {
		c.frozen, err = c.stage.freezeFixed(c.expected, h.fixedStageKeys.FixedStageStoreKey(key.String()))
		if err != nil {
			h.endFixedClose()
			return nil, errors.Join(err, c.stage.Close())
		}
		return nil, nil
	}
	sealed, err := c.stage.sealWithClose(h.closeFixedStage)
	if err != nil {
		return nil, errors.Join(err, c.stage.Close())
	}
	return sealed, nil
}

type captureChunk struct {
	data    []byte
	written chan error
	hashed  chan struct{}
	queued  bool
}

// Each worker processes the same immutable buffers in order. A chunk cannot
// be overwritten until both the filesystem write and its digest have finished.
type captureGroups struct {
	stage  *DirectStage
	memory StagingLease
	chunks [captureBuffers]captureChunk
	next   int
	writes chan *captureChunk
	hashes chan *captureChunk
}

func newCaptureGroups(stage *DirectStage, budget StagingBudget) *captureGroups {
	lease, err := newStageLease(stage.writer.ctx, budget, StageHandlerBuffer)
	if err != nil {
		return nil
	}
	if lease != nil {
		if err := lease.Reserve(captureCapacity); err != nil {
			lease.Close()
			return nil
		}
	}
	g := &captureGroups{stage: stage, memory: lease,
		writes: make(chan *captureChunk, captureBuffers), hashes: make(chan *captureChunk, captureBuffers)}
	for i := range g.chunks {
		g.chunks[i] = captureChunk{data: make([]byte, 0, captureChunkSize),
			written: make(chan error, 1), hashed: make(chan struct{}, 1)}
	}
	go func() {
		for b := range g.writes {
			b.written <- stage.writeReservedCapture(b.data)
		}
	}()
	go func() {
		for b := range g.hashes {
			_, _ = stage.hash.Write(b.data)
			b.hashed <- struct{}{}
		}
	}()
	return g
}

func (b *captureChunk) wait() error {
	if !b.queued {
		return nil
	}
	err := <-b.written
	<-b.hashed
	b.queued = false
	b.data = b.data[:0]
	return err
}

func (g *captureGroups) append(data []byte) error {
	for len(data) > 0 {
		b := &g.chunks[g.next]
		if err := b.wait(); err != nil {
			return err
		}
		n := min(len(data), cap(b.data)-len(b.data))
		b.data = append(b.data, data[:n]...)
		data = data[n:]
		if len(b.data) == cap(b.data) {
			if err := g.submit(b); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *captureGroups) submit(b *captureChunk) error {
	if err := g.stage.writer.ctx.Err(); err != nil {
		return err
	}
	// Memory is already charged. Reserve the actual disk write before the
	// immutable chunk is handed to the worker; keep both charges in flight.
	if l := g.stage.writer.lease; l != nil {
		if err := l.Reserve(int64(len(b.data))); err != nil {
			return errors.Join(ErrStagingBudgetExceeded, err)
		}
	}
	b.queued = true
	g.writes <- b
	g.hashes <- b
	g.next = (g.next + 1) % len(g.chunks)
	return nil
}

// No other writer uses the stage while groups are active.
func (s *DirectStage) writeReservedCapture(b []byte) error {
	n, err := 0, s.writer.ctx.Err()
	if err == nil {
		n, err = s.file.Write(b)
		s.size += int64(n)
	}
	if n != len(b) {
		if l := s.writer.lease; l != nil {
			l.Release(int64(len(b) - n))
		}
		if err == nil {
			err = io.ErrShortWrite
		}
	}
	return err
}

func (g *captureGroups) close(flush bool) error {
	var err error
	if b := &g.chunks[g.next]; flush && !b.queued && len(b.data) > 0 {
		err = g.submit(b)
	}
	for i := range g.chunks {
		b := &g.chunks[i]
		err = errors.Join(err, b.wait())
		b.data = nil
	}
	close(g.writes)
	close(g.hashes)
	closeStageLease(g.memory)
	return err
}
