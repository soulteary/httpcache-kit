package httpcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
)

type responseStageKey struct{}

// A slot belongs to one upstream call of one miss. Transport retries may
// produce several responses, only one of which reaches the handler.
type responseStageSlot struct {
	provider DirectStageProvider
	budget   StagingBudget

	mu            sync.Mutex
	response      *http.Response
	body          responseStageOffer
	final         bool
	done          bool
	allowFixed    bool
	fixedResponse *http.Response
	fixedLength   int64
}

// OfferFixedLengthResponse marks the original fixed-length response of an
// ordinary download for deferred close. Call it before normalizing lengths or
// applying replacements. The reverse proxy must also call SelectResponseStage
// for the exact final response before committing headers. Content-addressed
// transports and responses whose original length is unknown must not offer.
func OfferFixedLengthResponse(ctx context.Context, response *http.Response) bool {
	slot, _ := ctx.Value(responseStageKey{}).(*responseStageSlot)
	if slot == nil || !slot.allowFixed || response == nil || response.StatusCode != http.StatusOK || response.ContentLength <= 0 {
		return false
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.done || slot.final {
		return false
	}
	slot.fixedResponse, slot.fixedLength = response, response.ContentLength
	return true
}

// NewResponseStage creates an optional file for a transport that must spool
// the response before returning it (for example, to verify its digest).
// The context must descend from the upstream request the Handler supplied.
// ErrDirectStageUnavailable means the transport can use its ordinary spool.
// Admission errors are returned to the caller without trying a second lease.
func NewResponseStage(ctx context.Context, spoolDir string, kind StageKind) (*DirectStage, error) {
	slot, _ := ctx.Value(responseStageKey{}).(*responseStageSlot)
	if slot == nil {
		return nil, ErrDirectStageUnavailable
	}
	slot.mu.Lock()
	available := !slot.final && !slot.done
	slot.mu.Unlock()
	if !available {
		return nil, ErrDirectStageUnavailable
	}
	stage, err := requestDirectStage(slot.provider, ctx, spoolDir, kind, slot.budget)
	if err != nil {
		return nil, err
	}
	// Verification consumes the upstream body. Reserve its delivery reader
	// while an ordinary spool can still serve as a fallback.
	if err := stage.openReader(); err != nil {
		return nil, errors.Join(ErrDirectStageUnavailable, err, stage.Close())
	}
	stage.data.slot = slot
	return stage, nil
}

// A forwarding cache can lack the optional native capability. An empty
// result is equivalent to the capability being unavailable.
func requestDirectStage(provider DirectStageProvider, ctx context.Context, dir string, kind StageKind, budget StagingBudget) (*DirectStage, error) {
	stage, err := provider.NewDirectStage(ctx, dir, kind, budget)
	if err != nil {
		if stage != nil {
			err = errors.Join(err, stage.Close())
		}
		return nil, err
	}
	if stage == nil {
		return nil, ErrDirectStageUnavailable
	}
	return stage, nil
}

// OfferResponseStage transfers ownership of body to the handler on success.
// The transport must use an independent OpenReader for response delivery,
// and must close body itself when the offer is rejected. An offer is valid
// only for a file created by NewResponseStage for this miss.
func OfferResponseStage(ctx context.Context, response *http.Response, body *SealedBody) bool {
	if body == nil || body.sealedReader == nil {
		return false
	}
	return offerStage(ctx, response, body)
}

type responseStageOffer interface {
	io.Closer
	responseSlot() *responseStageSlot
}

func offerStage(ctx context.Context, response *http.Response, body responseStageOffer) bool {
	slot, _ := ctx.Value(responseStageKey{}).(*responseStageSlot)
	if slot == nil || response == nil || body.responseSlot() != slot {
		return false
	}
	slot.mu.Lock()
	if slot.done || slot.final || slot.body == body {
		slot.mu.Unlock()
		return false
	}
	old := slot.body
	slot.body, slot.response = body, response
	slot.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return true
}

// SelectResponseStage selects an offered file for the exact final response.
// A reverse proxy should call this from ModifyResponse, after applying its
// response policy. Calling it with a replacement response drops an earlier
// offer. The handler also checks the actual streamed length and digest.
func SelectResponseStage(ctx context.Context, response *http.Response) {
	slot, _ := ctx.Value(responseStageKey{}).(*responseStageSlot)
	if slot == nil {
		return
	}
	slot.mu.Lock()
	slot.final = true
	if response == nil || response != slot.fixedResponse || response.ContentLength != slot.fixedLength {
		slot.fixedLength = 0
	}
	slot.fixedResponse = nil
	var rejected responseStageOffer
	if response == nil || response != slot.response {
		rejected = slot.body
		slot.response, slot.body = nil, nil
	}
	slot.mu.Unlock()
	if rejected != nil {
		_ = rejected.Close()
	}
}

// Final headers close the offer window. A nonselected response still has its
// own open delivery reader until the proxy has finished copying its body.
func (s *responseStageSlot) take() (responseStageOffer, int64) {
	if s == nil {
		return nil, 0
	}
	s.mu.Lock()
	body, selected, fixed := s.body, s.final, s.fixedLength
	s.done, s.body, s.response = true, nil, nil
	s.fixedResponse = nil
	s.mu.Unlock()
	if !selected {
		if body != nil {
			_ = body.Close()
		}
		return nil, 0
	}
	return body, fixed
}

func (h *Handler) captureResponse(rw *responseStreamer, r *cacheRequest, res *Resource, source io.Reader, slot *responseStageSlot, verified responseStageOffer, fixedLength int64) (ReadSeekCloser, error) {
	singleBody := slot != nil && res.Status() == http.StatusOK &&
		combinedHeaderValues(res.Header(), "Vary") == "" && res.Header().Get("Content-Range") == ""
	if verified != nil {
		if singleBody {
			if pending, ok := verified.(*PendingBody); ok {
				rw.pendingOutput = &forwardedDigest{hash: sha256.New()}
				pending.armed.Store(true)
				rw.commitStagingHeaders(r.Request, "MISS", true)
				return capturePendingResponse(r.Context(), rw, res, source, pending)
			}
			rw.commitStagingHeaders(r.Request, "MISS", true)
			return captureVerifiedResponse(rw, res, source, verified.(*SealedBody))
		}
		_ = verified.Close()
	}
	if singleBody {
		stage, err := requestDirectStage(h.directStages, r.Context(), h.tempDir, StageHandlerBody, h.stagingBudget)
		if !errors.Is(err, ErrDirectStageUnavailable) {
			if err != nil {
				rw.commitStagingHeaders(r.Request, "MISS", false)
				return nil, err
			}
			length, _ := expectedBodySize(res.Header())
			capture := &directResponseCapture{
				stage: stage, budget: h.stagingBudget, expected: length,
				fixed: fixedLength > 0 && fixedLength == length,
			}
			rw.directCapture = capture
			rw.commitStagingHeaders(r.Request, "MISS", true)
			return capture.finish(h, rw, res, source, r.Key)
		}
	}
	stage, err := newHandlerStage(r.Context(), h.tempDir, h.stagingBudget)
	rw.commitStagingHeaders(r.Request, "MISS", err == nil)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(&stagingWriter{ctx: r.Context(), w: stage.File, lease: stage.lease}, source)
	if err == nil {
		_, err = stage.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = stage.Close()
		return nil, err
	}
	return stage, nil
}

func captureVerifiedResponse(rw *responseStreamer, res *Resource, source io.Reader, body *SealedBody) (ReadSeekCloser, error) {
	digest := sha256.New()
	n, err := io.Copy(digest, source)
	if err == nil {
		err = rw.completeResponse(res, n)
	}
	if err == nil {
		var sum [sha256.Size]byte
		digest.Sum(sum[:0])
		if n != body.Size() || sum != body.SHA256() {
			err = errors.New("forwarded representation differs from verified response stage")
		}
	}
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	return body, nil
}

// Called only after the pipe reaches EOF, which synchronizes with the last
// downstream Write. A short client write can follow a successful pipe write.
func (rw *responseStreamer) completeResponse(res *Resource, n int64) error {
	if rw.deliveryErr != nil {
		return rw.deliveryErr
	}
	if res.Header().Get("Content-Length") != "" {
		length, valid := expectedBodySize(res.Header())
		if !valid || n != length {
			return fmt.Errorf("received %d response bytes with Content-Length %q", n, res.Header().Get("Content-Length"))
		}
	}
	return nil
}
