package httpcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"time"
)

// A frozen stage has exactly one owner. No writable stage handle survives
// transfer. Its read anchor and lease are held until commit or cleanup.
type fixedStageFile struct {
	writer *os.File
	body   *SealedBody
}

// FixedStageKeyProvider identifies the native key a cache passes to StoreContext.
// A cache wrapper that rewrites keys must apply the same transformation here.
type FixedStageKeyProvider interface {
	FixedStageStoreKey(key string) string
}

func (*cache) FixedStageStoreKey(key string) string { return key }

// Only live handoffs need a token. A successful store, invalidation or purge
// detaches it, so even an evicted or expired replacement still fences out
// earlier candidates. Concurrent candidates share a token until one publishes.
type fixedStageFence struct {
	key   string
	users int
}

func (c *cache) watchFixedStage(key string) *fixedStageFence {
	c.lruMutex.Lock()
	defer c.lruMutex.Unlock()
	if c.fixedStages == nil {
		c.fixedStages = make(map[string]*fixedStageFence)
	}
	f := c.fixedStages[key]
	if f == nil {
		f = &fixedStageFence{key: key}
		c.fixedStages[key] = f
	}
	f.users++
	return f
}

func (c *cache) releaseFixedStage(f *fixedStageFence) {
	c.lruMutex.Lock()
	defer c.lruMutex.Unlock()
	f.users--
	if f.users == 0 && c.fixedStages[f.key] == f {
		delete(c.fixedStages, f.key)
	}
}

// StoreContext holds the generation and destination-key writer locks here.
func (c *cache) validateFixedStage(body *SealedBody, keys []string) error {
	f := body.data.fence
	if body.data.owner != c || len(keys) != 1 || keys[0] != f.key {
		return errors.New("deferred response has a different publication target")
	}
	c.lruMutex.RLock()
	defer c.lruMutex.RUnlock()
	if c.fixedStages[f.key] != f {
		return errors.New("deferred response superseded before publication")
	}
	return nil
}

func (s *DirectStage) freezeFixed(expected int64, key string) (*fixedStageFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := s.prepareSealLocked()
	if err != nil {
		return nil, err
	}
	if s.size != expected {
		return nil, errors.New("fixed-length staging file has the wrong size")
	}
	if err := s.writer.ctx.Err(); err != nil {
		return nil, err
	}
	d := s.data
	d.fence = d.owner.watchFixedStage(key)
	d.identity, d.size = info, s.size
	d.digest = [sha256.Size]byte(s.hash.Sum(nil))
	frozen := &fixedStageFile{writer: s.file, body: &SealedBody{d.newReader()}}
	s.file, s.writer.w, s.hash = nil, nil, nil
	s.closed, s.sealed = true, true
	return frozen, nil
}

func (f *fixedStageFile) seal(closeWriter func(*os.File) error) error {
	err := closeWriter(f.writer)
	f.writer = nil // Close can report a writeback error after releasing the fd.
	if err != nil {
		return err
	}
	d := f.body.data
	info, err := d.reader.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, d.identity) || info.Size() != d.size || !info.ModTime().Equal(d.identity.ModTime()) {
		return errors.New("fixed-length staging file changed after handoff")
	}
	return nil
}

func (h *Handler) beginFixedClose() bool {
	select {
	case h.fixedCloseSlots <- struct{}{}:
		if h.beginWrite() {
			return true
		}
		<-h.fixedCloseSlots
	default:
	}
	return false
}

func (h *Handler) endFixedClose() {
	<-h.fixedCloseSlots
	h.endWrite()
}

// A pending store retains request values after client EOF. Its cancellation
// parent is the handler, so a shutdown abort reaches it before Shutdown returns.
type fixedStoreContext struct {
	context.Context
	request context.Context
}

func (c fixedStoreContext) Value(key any) any {
	// The lifetime context owns its cancellation state, including Cause.
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.request.Value(key)
}

// beginFixedClose enrolled this task before the PENDING trailer was set.
// Only immutable request metadata crosses the handoff to the worker.
func (h *Handler) storeFixedCapture(f *fixedStageFile, res *Resource, r *cacheRequest, complete func()) {
	key, at := r.Key.String(), r.Time
	lifetime, cancel := context.WithCancel(h.fixedCloseCtx)
	ctx := fixedStoreContext{Context: lifetime, request: r.Context()}
	if h.Shared {
		res.RemovePrivateHeaders()
	}
	go func() {
		defer h.endFixedClose()
		defer callComplete(complete)
		defer cancel()
		err := f.seal(h.closeFixedStage)
		if err == nil {
			err = h.fixedCloseCtx.Err()
		}
		if err == nil {
			res.ReadSeekCloser = f.body
			err = h.publishResource(ctx, res, at, key)
		}
		f.body.data.owner.releaseFixedStage(f.body.data.fence)
		h.recordStoreResult([]string{key}, err)
		// Removal can fail transiently. Keep the inode, quota and bounded
		// worker slot until cleanup completes or the process exits. A retry
		// uses the read anchor; it never reuses the writable descriptor.
		if err := f.body.Close(); err != nil {
			h.errorf("failed to clean deferred response file: %v", err)
			for delay := time.Second; err != nil; delay = min(2*delay, time.Minute) {
				time.Sleep(delay)
				err = f.body.Close()
			}
		}
	}()
}
