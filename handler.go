package httpcache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	logger "github.com/soulteary/logger-kit/v3"
)

const (
	CacheHeader     = "X-Cache"
	ProxyDateHeader = "Proxy-Date"
	// CacheStagingHeader reports handler-body staging admission or a PENDING
	// handoff. Store and a deferred file close can still fail.
	CacheStagingHeader = "X-Cache-Staging"
)

var Writes sync.WaitGroup

var storeable = map[int]bool{
	http.StatusOK:                   true,
	http.StatusFound:                true,
	http.StatusNonAuthoritativeInfo: true,
	http.StatusMultipleChoices:      true,
	http.StatusMovedPermanently:     true,
	http.StatusGone:                 true,
	http.StatusNotFound:             true,
}

var cacheableByDefault = map[int]bool{
	http.StatusOK:                   true,
	http.StatusFound:                true,
	http.StatusNotModified:          true,
	http.StatusNonAuthoritativeInfo: true,
	http.StatusMultipleChoices:      true,
	http.StatusMovedPermanently:     true,
	http.StatusGone:                 true,
	http.StatusPartialContent:       true,
}

// HandlerOptions holds optional configuration for NewHandlerWithOptions.
// Logger injected here is used by the handler for all debug/error logging;
// if nil, the package-level logger (see SetLogger) is used.
type HandlerOptions struct {
	// DirectStage allows a compatible native cache to publish a single staged body.
	// The underlying CacheConfig must also enable DirectStage.
	DirectStage bool
	// DeferFixedStageClose allows a bounded set of explicitly offered HTTP/1.1
	// fixed-length responses to finish delivery before the writable file closes.
	// Requires DirectStage and StagingBudget. See OfferFixedLengthResponse.
	DeferFixedStageClose bool
	// VaryMetadataLookup permits a capable cache to select a variant from a
	// verified discovery record without reading its unused response body.
	VaryMetadataLookup bool
	Logger             *logger.Logger
	// StagingBudget accounts for the response copy retained through Store.
	StagingBudget StagingBudget
	// TempDir selects the handler staging directory; empty uses os.TempDir.
	TempDir string
	// RequestKey is a trusted application policy for logical identities. It
	// must preserve method and Vary separation and may only merge URLs whose
	// content identity the application has independently verified. It never
	// changes the upstream request URL. Errors reject the request with 400.
	RequestKey func(*http.Request) (Key, error)
	// MissCoordinator optionally serializes fills across handler instances.
	MissCoordinator MissCoordinator

	// StaleMarkerTTL is how long the handler remembers an invalidation for a
	// Cache that does not implement StaleAt itself.
	//
	// It must be at least as long as that Cache retains entries: the marker is
	// the only record that entries older than it are pre-mutation, so expiring
	// it first republishes them as fresh. Only the implementation knows its
	// own retention, which is why this is a knob rather than a constant.
	//
	// Zero means DefaultCacheTTL. A Cache that implements StaleAt keeps its
	// own record and ignores this.
	StaleMarkerTTL time.Duration
}

type Handler struct {
	// Shared reports whether this cache is shared between users (a reverse
	// proxy) rather than private to one (a browser-style cache).
	//
	// It defaults to false, which is the *private* cache profile: responses
	// marked "Cache-Control: private" and responses to requests carrying an
	// Authorization header are storable. Deploying a shared cache without
	// setting this serves one user's response to another. Prefer
	// NewSharedHandler, which cannot be forgotten.
	Shared             bool
	upstream           http.Handler
	validator          *Validator
	cache              Cache
	metrics            Metrics
	log                *logger.Logger
	stagingBudget      StagingBudget
	tempDir            string
	requestKey         func(*http.Request) (Key, error)
	missCoordinator    MissCoordinator
	varyMetadataLookup bool
	directStages       DirectStageProvider
	fixedStageKeys     FixedStageKeyProvider
	fixedCloseSlots    chan struct{}
	closeFixedStage    func(*os.File) error
	fixedCloseCtx      context.Context
	abortFixedCloses   context.CancelFunc

	lifecycleMu sync.Mutex
	writes      sync.WaitGroup
	closing     bool
	flightsMu   sync.Mutex
	flights     map[string]*missFlight

	// localStaleMu guards localStale and localFresh.
	localStaleMu sync.Mutex
	// localStale records invalidation times for a Cache that cannot report
	// them itself. Unused when the cache implements staleAtChecker.
	localStale map[string]time.Time
	// localFresh records full-precision fetch/validation generations for a
	// third-party Cache. Such a cache may return Resources without SetStoredAt,
	// leaving only second-granular HTTP dates; a validation in the same second
	// as a mutation would otherwise remain stale for the marker's lifetime.
	localFresh map[string]*localFreshProof
	// localPublications bind fallback freshness evidence to
	// a stable retrieval, even when an opaque backend completes writes late.
	localPublications map[string]*localPublication
	// localStaleTTL is how long those markers are kept; see
	// HandlerOptions.StaleMarkerTTL.
	localStaleTTL time.Duration
}

type missFlight struct {
	done chan struct{}
}

// NewHandler returns a private cache handler with default options
// (package-level logger). Use NewSharedHandler for a cache that is shared
// between users, such as a reverse proxy.
func NewHandler(cache Cache, upstream http.Handler) *Handler {
	return NewHandlerWithOptions(cache, upstream, nil)
}

// NewSharedHandler returns a cache handler configured as a shared cache: it
// refuses to store "Cache-Control: private" responses and responses to
// authorized requests unless they are explicitly marked public or carry
// s-maxage, and it strips headers listed in "private" before storing.
//
// This is the constructor to use for a reverse proxy. NewHandler leaves
// Shared false, which is correct for a per-user cache and unsafe for a
// shared one.
func NewSharedHandler(cache Cache, upstream http.Handler) *Handler {
	h := NewHandlerWithOptions(cache, upstream, nil)
	h.Shared = true
	return h
}

// NewHandlerWithOptions returns a cache handler with the given options.
// If opts.Logger is set, it is used for handler logging; otherwise the package-level logger is used.
func NewHandlerWithOptions(cache Cache, upstream http.Handler, opts *HandlerOptions) *Handler {
	h := &Handler{
		upstream:  upstream,
		cache:     cache,
		validator: &Validator{upstream},
		Shared:    false,
		metrics:   getDefaultMetrics(),
		flights:   make(map[string]*missFlight),
	}
	if opts != nil && opts.Logger != nil {
		h.log = opts.Logger
	}
	if opts != nil && opts.StaleMarkerTTL > 0 {
		h.localStaleTTL = opts.StaleMarkerTTL
	}
	if opts != nil {
		if opts.DirectStage && opts.MissCoordinator == nil {
			h.directStages, _ = cache.(DirectStageProvider)
			h.closeFixedStage = (*os.File).Close
			if opts.DeferFixedStageClose && opts.StagingBudget != nil && h.directStages != nil {
				h.fixedStageKeys, _ = cache.(FixedStageKeyProvider)
			}
			if h.fixedStageKeys != nil {
				h.fixedCloseSlots = make(chan struct{}, 32)
				h.fixedCloseCtx, h.abortFixedCloses = context.WithCancel(context.Background())
			}
		}
		h.varyMetadataLookup = opts.VaryMetadataLookup
		h.stagingBudget, h.tempDir = opts.StagingBudget, opts.TempDir
		h.requestKey, h.missCoordinator = opts.RequestKey, opts.MissCoordinator
	}
	return h
}

func (h *Handler) logRef() *logger.Logger {
	if h.log != nil {
		return h.log
	}
	return cacheLogger
}

// metricsRef returns the handler's recorder, never nil.
//
// Same shape as logRef, and for the same reason: the field can be unset. It
// matters more here than it used to -- metrics was a *CacheMetrics whose
// nil-receiver methods were harmless no-ops, while an unset Metrics interface
// panics on the first record.
func (h *Handler) metricsRef() Metrics {
	if h.metrics != nil {
		return h.metrics
	}
	return NopMetrics{}
}

func (h *Handler) debugf(format string, args ...interface{}) {
	if IsDebugLogging() {
		h.logRef().Debug().Msgf(format, args...)
	}
}

func (h *Handler) errorf(format string, args ...interface{}) {
	h.logRef().Error().Msgf(format, args...)
}

// SetMetrics sets the recorder for this handler.
//
// Passing nil installs [NopMetrics] rather than a nil interface, which
// would panic the first time the handler recorded anything.
func (h *Handler) SetMetrics(m Metrics) {
	if m == nil {
		m = NopMetrics{}
	}
	h.metrics = m
}

func (h *Handler) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	cReq, err := newCacheRequest(r)
	if err != nil {
		http.Error(rw, "invalid request: "+err.Error(),
			http.StatusBadRequest)
		return
	}
	if h.requestKey != nil {
		cReq.Key, err = h.requestKey(r)
		if err != nil {
			http.Error(rw, "invalid cache identity", http.StatusBadRequest)
			return
		}
	}

	if !cReq.isCacheable() {
		h.debugf("request not cacheable")
		if h.metrics != nil {
			h.metricsRef().RecordCacheSkip()
		}
		h.pipeUpstream(rw, cReq)
		return
	}

	res, err := h.lookup(cReq)
	if err != nil && err != ErrNotFoundInCache {
		http.Error(rw, "lookup error: "+err.Error(),
			http.StatusInternalServerError)
		return
	}

	if err == ErrNotFoundInCache {
		var found bool
		res, found = h.resolveMiss(rw, cReq)
		if !found {
			return
		}
	}

	h.serveCachedResponse(rw, cReq, res)
}

func (h *Handler) cacheType() string {
	if h.Shared {
		return "shared"
	}
	return "private"
}

// resolveMiss serves an upstream response or waits for the current miss leader.
// A true result is a cached resource that still needs the ordinary hit checks.
func (h *Handler) resolveMiss(rw http.ResponseWriter, cReq *cacheRequest) (*Resource, bool) {
	if cReq.CacheControl.Has("only-if-cached") {
		http.Error(rw, "key not in cache", http.StatusGatewayTimeout)
		return nil, false
	}
	h.debugf("%s %s not in %s cache", cReq.Method, cReq.URL.String(), h.cacheType())
	if h.metrics != nil {
		h.metricsRef().RecordCacheMiss(cReq.Method)
	}
	for {
		if cReq.Context().Err() != nil {
			return nil, false
		}
		flight, leader := h.claimMiss(cReq.Key.String())
		if leader {
			return h.leadMiss(rw, cReq, func() { h.finishMiss(cReq.Key.String(), flight) })
		}

		select {
		case <-flight.done:
			res, err := h.recheckMiss(cReq)
			if err == nil {
				// An invalidation can race the leader's completed Store. Return
				// through the ordinary hit checks rather than bypass validation.
				return res, true
			}
			if h.missCoordinator != nil {
				// The leader could not store this response. Compete for a new
				// coordinated fill without growing the stack or recording this
				// client's original miss again after every other failed fill.
				continue
			}
			h.passUpstream(rw, cReq, nil)
			return nil, false
		case <-cReq.Context().Done():
			return nil, false
		}
	}
}

func (h *Handler) serveCachedResponse(rw http.ResponseWriter, cReq *cacheRequest, res *Resource) {
	h.debugf("%s %s found in %s cache", cReq.Method, cReq.URL.String(), h.cacheType())
	// Validation can close the old body before a refetch. Release it exactly
	// once even if the downstream writer aborts while delivering that refetch.
	closed := false
	closeBody := func() {
		if !closed {
			closed = true
			if err := res.Close(); err != nil {
				h.errorf("Error closing resource: %s", err.Error())
			}
		}
	}
	defer closeBody()
	if h.needsValidation(res, cReq) && !h.validateCachedResponse(rw, cReq, res, closeBody) {
		return
	}

	h.debugf("serving from cache")
	res.Header().Set(CacheHeader, "HIT")
	if h.metrics != nil {
		h.metricsRef().RecordCacheHit(cReq.Method)
	}
	h.serveResource(res, rw, cReq)
}

// validateCachedResponse returns true only when res is safe to serve. Otherwise
// it closes the retrieved resource and writes an error or a full refetch.
func (h *Handler) validateCachedResponse(rw http.ResponseWriter, cReq *cacheRequest, res *Resource, closeBody func()) bool {
	if cReq.CacheControl.Has("only-if-cached") {
		// The disk backend holds a file descriptor per retrieved resource;
		// even entries that cannot be served must be closed on every refresh.
		closeBody()
		http.Error(rw, "key was in cache, but required validation", http.StatusGatewayTimeout)
		return false
	}

	h.debugf("validating cached response")
	previousVary := combinedHeaderValues(res.Header(), "Vary")
	valid, served := h.validateUpstreamResponse(rw, cReq, res)
	if served {
		closeBody()
		return false
	}
	if !valid {
		h.debugf("response is changed")
		closeBody()
		h.refetchOriginalResponse(rw, cReq)
		return false
	}
	h.debugf("response is valid")
	keys := cReq.validationKeys()
	varyChanged := !sameVaryFields(previousVary, combinedHeaderValues(res.Header(), "Vary"))
	if !h.isCacheable(res, cReq) || varyChanged {
		// A 304 can withdraw permission to reuse the stored response. Do not
		// freshen a formerly public object or leave the old policy available.
		// A changed Vary field set also needs a full Store to rebuild both the
		// base discovery entry and the variant key. Keep old keys stale even
		// if that refetch fails, rather than refreshing the old selection rule.
		closeBody()
		if varyChanged {
			h.refetchChangedVaryResponse(rw, cReq, res)
		} else {
			h.refetchOriginalResponse(rw, cReq)
		}
		return false
	}
	if h.Shared {
		// Apply field-qualified private directives introduced by the 304
		// before persisting or serving its merged metadata, just as Store does.
		res.RemovePrivateHeaders()
	}
	if !h.freshenValidatedResponse(res, keys) {
		closeBody()
		h.refetchOriginalResponse(rw, cReq)
		return false
	}
	return true
}

func sameVaryFields(first, second string) bool {
	firstFields, secondFields := parseVary(first), parseVary(second)
	slices.Sort(firstFields)
	slices.Sort(secondFields)
	return slices.Equal(slices.Compact(firstFields), slices.Compact(secondFields))
}

func (cReq *cacheRequest) validationKeys() []string {
	// Include the actual discovery key: HEAD can retrieve GET and then select
	// its Vary variant, so the request key alone does not fence other variants.
	// Otherwise the variant's older Proxy-Date makes it stale again on every
	// subsequent request until the base invalidation marker is swept.
	keys := []string{cReq.Key.String()}
	if cReq.discoveryKey != "" && cReq.discoveryKey != keys[0] {
		keys = append(keys, cReq.discoveryKey)
	}
	if cReq.servedKey != "" && !slices.Contains(keys, cReq.servedKey) {
		keys = append(keys, cReq.servedKey)
	}
	return keys
}

func (h *Handler) fenceValidationKeys(cReq *cacheRequest) {
	keys := cReq.validationKeys()
	h.recordStale(keys...)
	h.cache.Invalidate(keys...)
}

func (h *Handler) refetchOriginalResponse(rw http.ResponseWriter, cReq *cacheRequest) {
	h.fenceValidationKeys(cReq)
	refetch := *cReq
	refetch.Time = Clock()
	h.passUpstream(rw, &refetch, nil)
}

func (h *Handler) refetchChangedVaryResponse(rw http.ResponseWriter, cReq *cacheRequest, res *Resource) {
	h.refetchVaryResponse(rw, cReq, combinedHeaderValues(res.Header(), "Vary"))
}

// refetchVaryResponse leaves closing the selected Resource to its caller.
// Full validation responses supply the replacement policy, not the old one.
func (h *Handler) refetchVaryResponse(rw http.ResponseWriter, cReq *cacheRequest, vary string) {
	if varyUsesClientValidators(vary) {
		// Removing a varied condition changes which representation the origin
		// selects. Preserve it, even when a 304 leaves no body to rebuild with.
		h.refetchOriginalResponse(rw, cReq)
		return
	}
	h.fenceValidationKeys(cReq)
	// Rebuilding the index needs a body even when the client's validators
	// match. Preserve other preconditions and Range at the origin, while the
	// delivery writer applies the original matching conditions to the client.
	fetch := cReq.Clone(cReq.Context())
	fetch.Header.Del("If-None-Match")
	fetch.Header.Del("If-Modified-Since")
	// Vary must describe the request that produced the stored response. Keep
	// the original base/policy identity, but select its variant from the
	// unconditional fetch rather than the client's removed validators.
	// The old keys were just invalidated. Record the rebuild after that
	// barrier for third-party caches tracked through localFresh as well.
	rebuilt := *cReq
	rebuilt.Request = fetch // Storage variants must describe the headers sent upstream.
	rebuilt.Time = Clock()
	h.streamVaryRebuild(rw, &rebuilt, cReq.Request)
}

func (h *Handler) freshenValidatedResponse(res *Resource, keys []string) bool {
	if err := h.freshenResource(res, keys...); err != nil {
		// The validation may have raced a newer invalidation, or the cache may
		// have failed to persist it. Fetch the current representation in full.
		h.debugf("freshening cached response failed: %v", err)
		return false
	}
	// Invalidate publishes its barrier before it waits for an active Freshen's
	// generation read lock. The marker can advance after Freshen's initial
	// check but before its header write returns. Recheck the validation START
	// time; the later header timestamp cannot establish the response's currency.
	for key, staleAt := range h.staleSnapshot(keys) {
		if !res.ReceivedAfter(staleAt) {
			h.debugf("validation for %q was superseded after freshening by invalidation at %s", key, staleAt)
			return false
		}
	}
	// Validator records when the conditional request began. cReq.Time predates
	// lookup and can precede a mutation even if validation itself began after it.
	// Freshen advances the persisted generation, but cannot clear lookup's
	// stale flag on this Resource. Clear it only after the ordered update so a
	// successfully validated response does not carry Warning: 110.
	res.markFresh()
	return true
}

// freshness returns the duration that a requested resource will be fresh for
func (h *Handler) freshness(res *Resource, r *cacheRequest) (time.Duration, error) {
	maxAge, err := res.MaxAge(h.Shared)
	if err != nil {
		return time.Duration(0), err
	}

	if r.CacheControl.Has("max-age") {
		reqMaxAge, err := r.CacheControl.Duration("max-age")
		if err != nil {
			return time.Duration(0), err
		}

		if reqMaxAge < maxAge {
			h.debugf("using request max-age of %s", reqMaxAge.String())
			maxAge = reqMaxAge
		}
	}

	age, err := res.Age()
	if err != nil {
		return time.Duration(0), err
	}

	if res.IsStale() {
		return time.Duration(0), nil
	}

	if hFresh := res.heuristicFreshness(h.Shared); hFresh > maxAge {
		h.debugf("using heuristic freshness of %q", hFresh)
		maxAge = hFresh
	}

	return maxAge - age, nil
}

func (h *Handler) needsValidation(res *Resource, r *cacheRequest) bool {
	// An explicit invalidation withdraws this representation. max-stale can
	// relax natural expiration, but cannot make an invalidated body reusable.
	if res.IsStale() {
		return true
	}
	freshness, err := h.freshness(res, r)
	if err != nil {
		h.debugf("error calculating freshness: %s", err.Error())
		return true
	}

	// must-revalidate, proxy-revalidate, and s-maxage constrain reuse only
	// after the stored response has become stale. A still-fresh response is
	// reusable without a conditional request even when it has no validator.
	// Once stale, these directives also prohibit satisfying the request via
	// max-stale, so check them before that exception below.
	if freshness <= 0 && res.MustValidate(h.Shared) {
		return true
	}

	if r.CacheControl.Has("min-fresh") {
		reqMinFresh, err := r.CacheControl.Duration("min-fresh")
		if err != nil {
			h.debugf("error parsing request min-fresh: %s", err.Error())
			return true
		}

		if freshness < reqMinFresh {
			h.debugf("resource is fresh, but won't satisfy min-fresh of %s", reqMinFresh)
			return true
		}
	}

	h.debugf("resource has a freshness of %s", freshness)

	if freshness <= 0 && r.CacheControl.Has("max-stale") {
		if len(r.CacheControl["max-stale"]) == 0 {
			h.debugf("resource is stale, but client sent max-stale")
			return false
		} else if maxStale, _ := r.CacheControl.Duration("max-stale"); maxStale >= (freshness * -1) {
			h.debugf("resource is stale, but within allowed max-stale period of %s", maxStale)
			return false
		}
	}

	return freshness <= 0
}

// pipeUpstream makes the request via the upstream handler, the response is not stored or modified
func (h *Handler) pipeUpstream(w http.ResponseWriter, r *cacheRequest) {
	rw, err := newResponseStreamer(w, "SKIP")
	if err != nil {
		h.debugf("error creating response streamer: %v", err)
		w.Header().Set(CacheHeader, "SKIP")
		h.upstream.ServeHTTP(w, r.Request)
		return
	}
	rw.deferHeaders = r.isStateChanging()
	rdr, err := rw.NextReader()
	if err != nil {
		h.debugf("error creating next stream reader: %v", err)
		w.Header().Set(CacheHeader, "SKIP")
		h.upstream.ServeHTTP(w, r.Request)
		return
	}
	defer func() { _ = rdr.Close() }()

	h.debugf("piping request upstream")
	go func() {
		h.upstream.ServeHTTP(rw, r.Request)
		_ = rw.Close()
	}()
	rw.WaitHeaders()

	if r.isStateChanging() {
		// A mutation's status and invalidation headers are complete as soon as
		// WriteHeader returns. Invalidate before committing them to the client:
		// once a successful mutation status is observable, a dependent GET must
		// no longer be able to use the pre-mutation representation. Do not wait
		// for the body, which an upstream may stream for a long time.
		res := NewResourceBytes(rw.StatusCode, nil, rw.responseHeader)
		if res.IsNonErrorStatus() {
			h.invalidateResource(res, r)
		}
		rw.CommitHeaders()
		_, _ = io.Copy(io.Discard, rdr)
		return
	}

	if r.Method != "HEAD" {
		// responseStreamer writes to the pipe before it writes to the client.
		// Keep consuming the pipe until the upstream handler finishes; closing
		// the reader as soon as headers arrive makes a handler whose first call
		// is Write fail that write before the client receives its body.
		_, _ = io.Copy(io.Discard, rdr)
		return
	}

	res := rw.Resource()
	res.RequestTime = r.Time
	defer func() { _ = res.Close() }()

	_ = h.freshenResource(res, r.Key.ForMethod("GET").String())
}

// passUpstream makes the request via the upstream handler and stores the result
// It uses streaming to avoid loading the entire response into memory for large files.
func (h *Handler) passUpstream(w http.ResponseWriter, r *cacheRequest, complete func()) {
	h.passUpstreamWithHandler(w, r, complete, h.upstream, Clock())
}

func (h *Handler) passUpstreamWithHandler(w http.ResponseWriter, r *cacheRequest, complete func(), upstream http.Handler, startedAt time.Time) {
	rw, err := newResponseStreamer(w, "MISS")
	if err != nil {
		defer callComplete(complete)
		h.debugf("error creating response streamer: %v", err)
		w.Header().Set(CacheHeader, "SKIP")
		upstream.ServeHTTP(w, r.Request)
		return
	}
	if h.stagingBudget != nil {
		rw.deferHeaders = true
		rw.retainHeader = true
		if deferred, ok := w.(interface {
			DeferStagingHeaders()
			FinishStagingHeaders()
		}); ok {
			deferred.DeferStagingHeaders()
			defer deferred.FinishStagingHeaders()
		}
	}
	rdr, err := rw.NextReader()
	if err != nil {
		defer callComplete(complete)
		h.debugf("error creating next stream reader: %v", err)
		w.Header().Set(CacheHeader, "SKIP")
		upstream.ServeHTTP(w, r.Request)
		return
	}

	t := startedAt
	h.debugf("passing request upstream")

	upstreamRequest := r.Request
	var slot *responseStageSlot
	if h.directStages != nil && r.Method == http.MethodGet && r.Header.Get("Range") == "" {
		slot = &responseStageSlot{provider: h.directStages, budget: h.stagingBudget,
			allowFixed: h.fixedCloseSlots != nil && r.ProtoMajor == 1 && r.ProtoMinor == 1}
		upstreamRequest = r.WithContext(context.WithValue(r.Context(), responseStageKey{}, slot))
		rw.captureReady = make(chan struct{})
	}
	go func() {
		upstream.ServeHTTP(rw, upstreamRequest)
		_ = rw.Close()
	}()
	rw.WaitHeaders()
	h.debugf("upstream responded headers in %s", Clock().Sub(t).String())

	// The committed snapshot is immutable. The live header map can already be
	// receiving trailer updates, even when the response has no body.
	res := NewResourceBytes(rw.StatusCode, nil, rw.responseHeader.Clone())
	// Store the precise local start of this upstream fetch. The cache uses it
	// to order an in-flight response against a concurrent invalidation without
	// relying on second-granular HTTP dates.
	res.RequestTime = t
	// Only the response selected before the final headers can hand a file to
	// this miss. Its delivery reader remains owned by the upstream handler.
	verified, fixedLength := slot.take()
	if !h.canStageResponse(res, r) {
		if verified != nil {
			_ = verified.Close()
		}
		h.debugf("resource is uncacheable")
		rw.commitStagingHeaders(r.Request, "SKIP", false)
		// Drain body so upstream goroutine can finish and client receives the response
		_, _ = io.Copy(io.Discard, rdr)
		_ = rdr.Close()
		// The upstream has finished before the pipe closes, so changing the
		// wrapped live headers here cannot race trailer publication.
		rw.Header().Set(CacheHeader, "SKIP")
		rw.finishStaging("SKIP")
		callComplete(complete)
		return
	}

	stage, err := h.captureResponse(rw, r, res, rdr, slot, verified, fixedLength)
	if err != nil {
		h.debugf("temporary response storage unavailable: %v, skipping cache", err)
		// Reserve never waits: drain the pipe to finish delivering the complete
		// origin response even when overlapping copies exhaust the budget.
		_, _ = io.Copy(io.Discard, rdr)
		_ = rdr.Close()
		rw.Header().Set(CacheHeader, "SKIP")
		rw.finishStaging("SKIP")
		callComplete(complete)
		return
	}
	_ = rdr.Close()
	var frozen *fixedStageFile
	if rw.directCapture != nil {
		frozen = rw.directCapture.frozen
	}
	if frozen != nil {
		rw.finishStaging("PENDING")
	} else {
		rw.finishStaging("ADMITTED")
	}
	upstreamDuration := Clock().Sub(t)
	res.ReadSeekCloser = stage

	// Record upstream duration metric
	if h.metrics != nil {
		h.metricsRef().RecordUpstreamDuration(r.Method, rw.StatusCode, upstreamDuration.Seconds())
	}

	proxyDate := Clock().Format(http.TimeFormat)
	if age, err := correctedAge(res.Header(), t, Clock()); err == nil {
		ageStr := strconv.Itoa(int(math.Ceil(age.Seconds())))
		res.Header().Set("Age", ageStr)
		rw.Header().Set("Age", ageStr)
	} else {
		h.debugf("error calculating corrected age: %s", err.Error())
	}

	rw.Header().Set(ProxyDateHeader, proxyDate)
	res.Header().Set(ProxyDateHeader, proxyDate) // so cached Resource.Age() uses receive time, not upstream Date

	// Store resource in background - errors won't affect client response
	if frozen != nil {
		h.storeFixedCapture(frozen, res, r, complete)
		return
	}
	h.storeResource(res, r, complete)
}

func (h *Handler) canStageResponse(res *Resource, r *cacheRequest) bool {
	// Protocols/statuses without body trailers cannot convey a later Reserve
	// refusal. Avoid staging a body whose final outcome could be invisible.
	return (h.stagingBudget == nil || canConveyStaging(r.Request, res.Status())) && h.isCacheable(res, r)
}

func canConveyStaging(req *http.Request, status int) bool {
	return req.ProtoAtLeast(1, 1) && req.Method != http.MethodHead &&
		status >= http.StatusOK && status != http.StatusNoContent &&
		status != http.StatusResetContent && status != http.StatusNotModified
}

func callComplete(complete func()) {
	if complete != nil {
		complete()
	}
}

// tempFileReadSeekCloser implements ReadSeekCloser for temporary files
type tempFileReadSeekCloser struct {
	file *os.File
	path string
}

func (t *tempFileReadSeekCloser) Read(p []byte) (n int, err error) {
	return t.file.Read(p)
}

func (t *tempFileReadSeekCloser) Seek(offset int64, whence int) (int64, error) {
	return t.file.Seek(offset, whence)
}

func (t *tempFileReadSeekCloser) Close() error {
	var err error
	if t.file != nil {
		err = t.file.Close()
	}
	// Clean up temp file after use
	if t.path != "" {
		if removeErr := os.Remove(t.path); removeErr != nil && err == nil {
			err = removeErr
		}
	}
	return err
}

// correctedAge adjusts the age of a resource for clock skew and travel time
// https://httpwg.github.io/specs/rfc7234.html#rfc.section.4.2.3
func correctedAge(h http.Header, reqTime, respTime time.Time) (time.Duration, error) {
	date, err := timeHeader("Date", h)
	if err != nil {
		return time.Duration(0), err
	}

	apparentAge := respTime.Sub(date)
	if apparentAge < 0 {
		apparentAge = 0
	}

	respDelay := respTime.Sub(reqTime)
	ageSeconds, err := intHeader("Age", h)
	if err != nil {
		return time.Duration(0), err
	}
	age := time.Second * time.Duration(ageSeconds)
	correctedAge := age + respDelay

	if apparentAge > correctedAge {
		correctedAge = apparentAge
	}

	residentTime := Clock().Sub(respTime)
	currentAge := correctedAge + residentTime

	return currentAge, nil
}

func (h *Handler) isCacheable(res *Resource, r *cacheRequest) bool {
	cc, err := res.cacheControl()
	if err != nil {
		h.errorf("Error parsing cache-control: %s", err.Error())
		return false
	}

	if !h.allowsResponseStorage(res, r, cc) {
		return false
	}

	if res.hasExplicitExpiration(h.Shared) {
		maxAge, err := res.MaxAge(h.Shared)
		// Retain immediately stale entries only when a later request can
		// validate them. Zero still suppresses heuristic freshness and must
		// never fall back to Expires or a less restrictive shared lifetime.
		return err == nil && (maxAge > 0 || res.HasValidators())
	}

	if _, ok := cacheableByDefault[res.Status()]; !ok && !cc.Has("public") {
		return false
	}

	return res.HasValidators() || res.heuristicFreshness(h.Shared) > 0
}

// allowsResponseStorage checks restrictions independent of response freshness.
func (h *Handler) allowsResponseStorage(res *Resource, r *cacheRequest, cc CacheControl) bool {
	if cc.Has("no-cache") || cc.Has("no-store") {
		return false
	}
	if varyWildcard(combinedHeaderValues(res.Header(), "Vary")) {
		return false
	}

	if cc.Has("private") && len(cc["private"]) == 0 && h.Shared {
		return false
	}

	if _, ok := storeable[res.Status()]; !ok {
		return false
	}

	return h.allowsAuthenticatedStorage(res, r, cc)
}

func (h *Handler) allowsAuthenticatedStorage(res *Resource, r *cacheRequest, cc CacheControl) bool {
	if !h.Shared {
		return true
	}
	if r.Header.Get("Authorization") != "" &&
		!cc.Has("public") && !cc.Has("s-maxage") {
		return false
	}

	return res.Header().Get("Authorization") == "" || cc.Has("must-revalidate") || cc.Has("s-maxage")
}

func (h *Handler) serveResource(res *Resource, w http.ResponseWriter, req *cacheRequest) {
	for key, headers := range res.Header() {
		for _, header := range headers {
			w.Header().Add(key, header)
		}
	}

	age, err := res.Age()
	if err != nil {
		http.Error(w, "Error calculating age: "+err.Error(),
			http.StatusInternalServerError)
		return
	}

	// http://httpwg.github.io/specs/rfc7234.html#warn.113
	if age > (time.Hour*24) && res.heuristicFreshness(h.Shared) > (time.Hour*24) {
		w.Header().Add("Warning", `113 - "Heuristic Expiration"`)
	}

	// http://httpwg.github.io/specs/rfc7234.html#warn.110
	freshness, err := h.freshness(res, req)
	if err != nil || freshness <= 0 {
		w.Header().Add("Warning", `110 - "Response is Stale"`)
	}

	h.debugf("resource is %s old, updating age from %s",
		age.String(), w.Header().Get("Age"))

	w.Header().Set("Age", fmt.Sprintf("%.f", math.Floor(age.Seconds())))
	w.Header().Set("Via", res.Via())

	// hacky handler for non-ok statuses
	if res.Status() != http.StatusOK {
		w = newClientPreconditionWriter(w, req.Request)
		w.WriteHeader(res.Status())
		_, _ = io.Copy(w, res)
	} else {
		http.ServeContent(w, req.Request, "", res.LastModified(), res)
	}
}

// invalidateResource invalidates the cache entries that a successful unsafe
// request has made stale, per RFC 7234 section 4.4.
//
// This used to only log: nothing was ever invalidated, so a resource that had
// been POSTed to, PUT or DELETEd kept being served from cache until its own
// freshness lifetime ran out.
func (h *Handler) invalidateResource(res *Resource, r *cacheRequest) {
	keys := h.invalidationKeys(res, r)
	if len(keys) == 0 {
		return
	}
	// Synchronously, before ServeHTTP returns.
	//
	// Invalidate only writes stale markers under a mutex, so there is nothing
	// to gain by deferring it -- and deferring it left a window in which the
	// unsafe request had already been answered while the previous
	// representation was still considered fresh, so an immediate or concurrent
	// GET could be served stale content after a successful mutation.
	h.recordStale(keys...)
	h.cache.Invalidate(keys...)
	h.debugf("invalidated %d key(s) after %s %s: %q", len(keys), r.Method, r.URL, keys)
}

// recordStale notes when keys were invalidated, for a Cache that cannot.
//
// A cache implementing staleAtChecker keeps this itself, so nothing is
// recorded for one; only a third-party Cache reaches this map.
func (h *Handler) recordStale(keys ...string) {
	if _, ok := h.cache.(staleAtChecker); ok {
		return
	}

	now := Clock()
	cutoff := now.Add(-h.staleMarkerTTL())

	h.localStaleMu.Lock()
	defer h.localStaleMu.Unlock()

	if h.localStale == nil {
		h.localStale = make(map[string]time.Time)
	}
	// Swept opportunistically here rather than on a timer: the map only grows
	// when unsafe requests arrive, so that is also when it is worth pruning.
	for key, at := range h.localStale {
		if at.Before(cutoff) {
			delete(h.localStale, key)
		}
	}
	for key, at := range h.localFresh {
		if at.at.Before(cutoff) {
			delete(h.localFresh, key)
		}
	}
	for _, key := range keys {
		h.localStale[key] = now
	}
}

// locallyFreshAfter reports whether the handler observed key being fetched or
// validated after an invalidation. It supplies the precision that the Cache
// interface cannot require from existing third-party implementations.
func (h *Handler) locallyFreshAfter(key string, staleAt time.Time) bool {
	if _, ok := h.cache.(staleAtChecker); ok {
		return false
	}
	h.localStaleMu.Lock()
	defer h.localStaleMu.Unlock()
	at, ok := h.localFresh[key]
	return ok && at.at.After(staleAt)
}

// resourceFreshAfter uses the generation evidence owned by the component that
// also owns invalidation ordering. A cache exposing StaleAt can compare its
// full-precision stored generation. For an opaque third-party cache, only the
// handler's request/validation start record proves that work did not begin
// before the mutation; a later file-write timestamp does not.
func (h *Handler) resourceFreshAfter(res *Resource, key string, staleAt time.Time) bool {
	if _, ok := h.cache.(staleAtChecker); ok {
		return res.StoredAfter(staleAt)
	}
	return res.handlerStoredAt.After(staleAt)
}

// staleAt reports when key was invalidated, from whichever record exists.
func (h *Handler) staleAt(key string) (time.Time, bool) {
	if checker, ok := h.cache.(staleAtChecker); ok {
		return checker.StaleAt(key)
	}

	h.localStaleMu.Lock()
	defer h.localStaleMu.Unlock()
	at, ok := h.localStale[key]
	return at, ok
}

// staleSnapshot reads the governed base/variant marker set at one
// linearization point whenever the cache supports it. Handler-owned fallback
// markers are copied under their single mutex. A legacy cache exposing only
// StaleAt is queried in reverse order so the normally governing base key
// (first in keys) is read last.
func (h *Handler) staleSnapshot(keys []string) map[string]time.Time {
	if checker, ok := h.cache.(staleSnapshotChecker); ok {
		return checker.StaleSnapshot(keys...)
	}
	if checker, ok := h.cache.(staleAtChecker); ok {
		snapshot := make(map[string]time.Time, len(keys))
		for i := len(keys) - 1; i >= 0; i-- {
			if at, marked := checker.StaleAt(keys[i]); marked {
				snapshot[keys[i]] = at
			}
		}
		return snapshot
	}

	h.localStaleMu.Lock()
	defer h.localStaleMu.Unlock()
	snapshot := make(map[string]time.Time, len(keys))
	for _, key := range keys {
		if at, marked := h.localStale[key]; marked {
			snapshot[key] = at
		}
	}
	return snapshot
}

// invalidationKeys returns the cache keys made stale by a successful unsafe
// request: the effective request URI, plus the URIs named by the response's
// Location and Content-Location headers.
//
// Both GET and HEAD keys are invalidated, because a HEAD response may have
// been stored separately. Cross-origin targets are ignored — a response must
// not be able to evict another origin's entries.
func invalidationKeys(res *Resource, r *cacheRequest) []string {
	base := NewKey("GET", r.URL, r.Header)
	keys := []string{base.String(), base.ForMethod("HEAD").String()}

	for _, header := range []string{"Location", "Content-Location"} {
		raw := res.Header().Get(header)
		if raw == "" {
			continue
		}
		u := r.sameOriginURL(raw)
		if u == nil {
			debugf("ignoring cross-origin or unparseable %s %q", header, raw)
			continue
		}
		k := NewKey("GET", u, r.Header)
		keys = append(keys, k.String(), k.ForMethod("HEAD").String())
	}
	return keys
}

func (h *Handler) storeResource(res *Resource, r *cacheRequest, complete func()) {
	if !h.beginWrite() {
		_ = res.Close()
		callComplete(complete)
		return
	}

	go func() {
		defer h.endWrite()
		defer callComplete(complete)
		defer func() { _ = res.Close() }()
		t := Clock()
		keys := []string{r.Key.String()}
		headers := res.Header()

		if h.Shared {
			res.RemovePrivateHeaders()
		}

		// store a secondary vary version
		if vary := combinedHeaderValues(headers, "Vary"); vary != "" {
			keys = append(keys, r.Key.Vary(vary, r.Request).String())
		}

		err := h.publishResource(context.WithoutCancel(r.Context()), res, r.Time, keys...)
		h.recordStoreResult(keys, err)
		h.debugf("stored resources %+v in %s", keys, Clock().Sub(t))
	}()
}

func (h *Handler) recordStoreResult(keys []string, err error) {
	if err != nil {
		h.errorf("storing resources %#v failed with error: %v", keys, err)
	}
	if h.metrics != nil {
		h.metrics.RecordStoreOperation(err == nil)
	}
}

// defaultStaleMarkerTTL is the handler's marker retention when
// HandlerOptions.StaleMarkerTTL is not set.
//
// The built-in cache's own default item TTL, which is the only retention the
// handler can guess at. A Cache keeping entries for longer must say so through
// StaleMarkerTTL, or implement staleAtChecker and keep the record itself --
// expiring a marker before the entries it judges republishes them as fresh.
const defaultStaleMarkerTTL = DefaultCacheTTL

// staleMarkerTTL is the configured handler-side marker retention.
func (h *Handler) staleMarkerTTL() time.Duration {
	if h.localStaleTTL > 0 {
		return h.localStaleTTL
	}
	return defaultStaleMarkerTTL
}

// staleAtChecker is an optional Cache capability: when a key was invalidated.
//
// The built-in cache implements it. A third-party Cache that does not simply
// gets the coarser base-entry fallback in lookup.
type staleAtChecker interface {
	StaleAt(key string) (time.Time, bool)
}

// staleSnapshotChecker is the multi-key form used after validating a Vary
// response. Implementations return all requested markers from one generation.
type staleSnapshotChecker interface {
	StaleSnapshot(keys ...string) map[string]time.Time
}

// lookupResource finds the best matching Resource for the
// request, or nil and ErrNotFoundInCache if none is found
func (h *Handler) lookup(req *cacheRequest) (*Resource, error) {
	return h.lookupRequest(req, false)
}

// cacheRechecker lets wrappers opt into quiet internal lookups while leaving
// the public Cache interface and legacy cache accounting unchanged.
type cacheRechecker interface {
	RetrieveForRecheck(string) (*Resource, error)
}

// coordinationRetriever preserves the built-in cache's package-private path.
type coordinationRetriever interface {
	retrieveUncounted(string) (*Resource, error)
}

func (h *Handler) recheckMiss(req *cacheRequest) (*Resource, error) {
	return h.lookupRequest(req, true)
}

// lookupBaseResource applies the same GET-to-HEAD fallback policy as lookup,
// without selecting a variant.
func (h *Handler) lookupBaseResource(req *cacheRequest) (*Resource, Key, error) {
	base, key, err := h.lookupBase(req, nil, h.generationRetriever(h.cache.Retrieve), false)
	return base.resource, key, err
}

func (h *Handler) lookupVaryResource(req *cacheRequest, base *Resource, lookupKey Key, vary string, retrieve func(string) (*Resource, error)) (*Resource, error) {
	if varyWildcard(vary) {
		_ = base.Close()
		return nil, ErrNotFoundInCache
	}
	// Whether the BASE entry was invalidated, read before it is closed.
	baseStale := base.IsStale()
	baseKey := lookupKey.String()
	variantKey := lookupKey.Vary(vary, req.Request).String()
	varied, err := retrieve(variantKey)
	// The primary entry is not the one we serve, and nothing else will
	// close it. Releasing it here is what keeps the disk backend from
	// leaking a file handle on every Vary lookup.
	_ = base.Close()
	if err != nil {
		return varied, err
	}
	if varied != nil {
		h.markInvalidatedResource(varied, variantKey, baseKey, baseStale)
	}
	req.servedKey = variantKey
	return varied, nil
}

// markInvalidatedResource judges every Vary variant against the base key's
// invalidation time. Refreshing one variant also replaces the base, and must
// not accidentally make the other variants fresh again. Cache-provided markers
// take precedence over the base entry's stale flag.
func (h *Handler) markInvalidatedResource(res *Resource, resourceKey, baseKey string, baseStale bool) {
	// Validation fences only its selected variant. An opaque cache may still
	// return that old entry as fresh, so enforce its independent marker too.
	if resourceKey != baseKey {
		if staleAt, marked := h.staleAt(resourceKey); marked && !h.resourceFreshAfter(res, resourceKey, staleAt) {
			res.MarkStale()
		}
	}
	if staleAt, marked := h.staleAt(baseKey); marked {
		// StoredAfter, not ReceivedAfter: HTTP dates are second-granular and
		// the marker is not, so a same-second revalidation must still clear it.
		if !h.resourceFreshAfter(res, resourceKey, staleAt) {
			res.MarkStale()
		}
	} else if baseStale {
		res.MarkStale()
	}
}

type cacheRequest struct {
	*http.Request
	Key          Key
	Time         time.Time
	CacheControl CacheControl

	// discoveryKey records the actual base used by lookup, including the GET
	// fallback for HEAD; servedKey records its selected Vary variant.
	discoveryKey, servedKey string
}

func newCacheRequest(r *http.Request) (*cacheRequest, error) {
	cc, err := ParseCacheControlHeaders(r.Header)
	if err != nil {
		return nil, err
	}

	if r.Proto == "HTTP/1.1" && r.Host == "" {
		return nil, errors.New("host header can't be empty")
	}

	return &cacheRequest{
		Request:      r,
		Key:          NewRequestKey(r),
		Time:         Clock(),
		CacheControl: cc,
	}, nil
}

// sameOriginURL resolves raw against the request URI and returns it only when
// it targets the same origin, shaped so that the resulting key matches what
// NewRequestKey would build for a direct request to that path. Returns nil for
// an unparseable or cross-origin reference.
func (r *cacheRequest) sameOriginURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	if u.Host != "" && !r.matchesOrigin(u) {
		return nil
	}
	return r.invalidationTarget(u)
}

func (r *cacheRequest) originScheme() string {
	if scheme := strings.ToLower(r.URL.Scheme); scheme != "" {
		return scheme
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func (r *cacheRequest) matchesOrigin(target *url.URL) bool {
	requestScheme := r.originScheme()
	targetScheme := strings.ToLower(target.Scheme)
	if targetScheme == "" {
		targetScheme = requestScheme
	}
	requestAuthority := r.Host
	if requestAuthority == "" {
		requestAuthority = r.URL.Host
	}
	requestHost, requestPort, requestOK := normalizedOriginAuthority(requestScheme, requestAuthority)
	targetHost, targetPort, targetOK := normalizedOriginAuthority(targetScheme, target.Host)
	return requestOK && targetOK && requestScheme == targetScheme &&
		strings.EqualFold(requestHost, targetHost) && requestPort == targetPort
}

// invalidationTarget preserves the request's URL form and the target's exact
// escaped path, query and authority spelling used in direct-request cache keys.
func (r *cacheRequest) invalidationTarget(u *url.URL) *url.URL {
	// RawPath is carried through: url.Parse records "/objects/a%2Fb" in
	// RawPath and the decoded "/objects/a/b" in Path, so dropping it produced
	// an invalidation key for a different resource than the one a direct
	// request is cached under.
	// An ABSOLUTE reference keeps its own path, empty included. Rebuilding it
	// as a relative one and resolving against the request made
	// "Location: http://example.org?q" inherit the mutation's path, so a
	// mutation at /orders/1 invalidated "/orders/1?q" and left the named
	// representation fresh. A genuinely relative query-only reference, "?q",
	// still inherits it, which is what RFC 3986 says.
	ref := &url.URL{Path: u.Path, RawPath: u.RawPath, RawQuery: u.RawQuery, ForceQuery: u.ForceQuery}
	if u.Scheme == "" && u.Host == "" {
		ref = r.URL.ResolveReference(ref)
	}
	target := *r.URL
	originForm := r.URL.Scheme == "" && r.URL.Host == ""
	// The scheme is part of an absolute-form cache key, so an absolute target
	// keeps the scheme it explicitly named after the same-origin check above.
	// A server normally receives origin-form request targets, where URL has
	// neither Scheme nor Host and Host lives on the Request itself. Keep that
	// shape even when Location is absolute: otherwise setting only Scheme
	// produces "http:/item", a different key from the direct request's
	// "/item". For absolute-form requests, the target's explicit scheme still
	// belongs in the key.
	if u.Scheme != "" && !originForm {
		target.Scheme = u.Scheme
	}
	if u.Host != "" && !originForm {
		// Origin equivalence does not imply identical URL spelling. Preserve an
		// explicitly written default port so the invalidation key is identical
		// to a direct absolute-form request for the URI named by Location.
		target.Host = u.Host
		target.User = u.User
	}
	target.Path = ref.Path
	target.RawPath = ref.RawPath
	// RFC 3986 treats an authority with an empty path as "/" for HTTP. Once
	// an absolute or network-path target is reshaped to origin-form, keeping
	// the empty path would make "?q" instead of the direct request's "/?q".
	if originForm && (u.Scheme != "" || u.Host != "") && target.Path == "" {
		target.Path = "/"
	}
	target.RawQuery = ref.RawQuery
	// ForceQuery too, or "/item?" and "/item" produce the same key while
	// NewRequestKey keeps them apart -- and, because target starts as a clone
	// of the mutation's URL, an inherited ForceQuery would otherwise add a "?"
	// to a target that never had one.
	target.ForceQuery = ref.ForceQuery
	target.Fragment = ""
	return &target
}

// normalizedOriginAuthority separates a URL authority into its case-insensitive
// host and effective port. An omitted HTTP(S) default port is equivalent to an
// explicitly written one, which a raw comparison of url.URL.Host cannot see.
func normalizedOriginAuthority(scheme, authority string) (host, port string, ok bool) {
	u, err := url.Parse("//" + authority)
	if err != nil || u.Host == "" {
		return "", "", false
	}
	host = u.Hostname()
	if host == "" {
		return "", "", false
	}
	port = u.Port()
	if port == "" {
		switch strings.ToLower(scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	} else {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", "", false
		}
		port = strconv.FormatUint(n, 10)
	}
	return host, port, true
}

func (r *cacheRequest) isStateChanging() bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	default:
		// HTTP invalidation is defined for every unsafe method, including
		// extension methods such as WebDAV PROPPATCH, MKCOL, and MOVE.
		return true
	}
}

func (h *Handler) beginWrite() bool {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	if h.closing {
		return false
	}
	h.writes.Add(1)
	Writes.Add(1) // retained for backward compatibility with existing callers
	return true
}

func (h *Handler) endWrite() {
	h.writes.Done()
	Writes.Done()
}

// Shutdown prevents new background cache writes and waits for writes already
// in progress. The caller should invoke it before closing the cache backend.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.lifecycleMu.Lock()
	h.closing = true
	h.lifecycleMu.Unlock()

	done := make(chan struct{})
	go func() {
		h.writes.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		if h.abortFixedCloses != nil {
			h.abortFixedCloses()
		}
		return ctx.Err()
	}
}

func (h *Handler) claimMiss(key string) (*missFlight, bool) {
	h.flightsMu.Lock()
	defer h.flightsMu.Unlock()
	if flight, ok := h.flights[key]; ok {
		return flight, false
	}
	flight := &missFlight{done: make(chan struct{})}
	h.flights[key] = flight
	return flight, true
}

func (h *Handler) finishMiss(key string, flight *missFlight) {
	h.flightsMu.Lock()
	if current, ok := h.flights[key]; ok && current == flight {
		delete(h.flights, key)
		close(flight.done)
	}
	h.flightsMu.Unlock()
}

func (r *cacheRequest) isCacheable() bool {
	if r.Method != "GET" && r.Method != "HEAD" {
		return false
	}

	if r.Header.Get("If-Match") != "" ||
		r.Header.Get("If-Unmodified-Since") != "" ||
		r.Header.Get("If-Range") != "" {
		return false
	}

	if maxAge, ok := r.CacheControl.Get("max-age"); ok && maxAge == "0" {
		return false
	}

	if r.CacheControl.Has("no-store") || r.CacheControl.Has("no-cache") {
		return false
	}

	return true
}

func newResponseStreamer(w http.ResponseWriter, cacheStatus string) (*responseStreamer, error) {
	pr, pw := io.Pipe()
	w.Header().Set(CacheHeader, cacheStatus)
	return &responseStreamer{
		ResponseWriter: w,
		cacheStatus:    cacheStatus,
		pipeReader:     pr,
		pipeWriter:     pw,
		C:              make(chan struct{}),
		commitC:        make(chan struct{}),
	}, nil
}

type responseStreamer struct {
	StatusCode int
	http.ResponseWriter
	cacheStatus      string
	sawInformational bool
	pipeReader       *io.PipeReader
	pipeWriter       *io.PipeWriter
	// deferHeaders postpones the client commit until invalidation or staging
	// admission has completed. State-changing responses use bufferedHeader.
	deferHeaders   bool
	bufferedHeader http.Header
	// Budgeted GET responses keep one live Header map across WriteHeader so
	// saved references and later Header calls update the same trailer values.
	retainHeader bool
	// responseHeader is the immutable header snapshot that was committed with
	// StatusCode. It is published by closing C, so WaitHeaders observes both,
	// even when the actual client commit is deliberately deferred.
	responseHeader http.Header
	// clientHeader may change delivery framing or report staging refusal while
	// responseHeader retains the origin metadata used for cache storage.
	clientHeader   http.Header
	stagingTrailer bool
	captureReady   chan struct{}
	directCapture  *directResponseCapture
	pendingOutput  *forwardedDigest
	deliveryErr    error // written by upstream; read only after pipe EOF
	// C is closed by WriteHeader to signal the headers' writing. headerOnce ensures it is closed at most once.
	C          chan struct{}
	commitC    chan struct{}
	headerOnce sync.Once
	commitOnce sync.Once
	committed  atomic.Bool
}

// Header implements http.ResponseWriter. Ordinary responses retain the
// wrapped writer's behavior. State-changing responses use a private copy until
// invalidation permits the client commit.
func (rw *responseStreamer) Header() http.Header {
	if !rw.deferHeaders || rw.retainHeader || rw.committed.Load() {
		return rw.ResponseWriter.Header()
	}
	if rw.bufferedHeader == nil {
		rw.bufferedHeader = rw.ResponseWriter.Header().Clone()
	}
	return rw.bufferedHeader
}

// WaitHeaders returns when WriteHeader has been called (i.e. rw.C is closed).
func (rw *responseStreamer) WaitHeaders() {
	for range rw.C {
	}
}

// A 101 switches the connection's protocol and terminates the HTTP exchange.
func isInformational(status int) bool {
	return status >= 100 && status < 200 && status != http.StatusSwitchingProtocols
}

// Write a provisional header block without changing the wrapped writer's
// live header map. net/http keeps that map across informational responses.
func writeInformational(w http.ResponseWriter, status int, header http.Header) {
	dst := w.Header()
	saved := maps.Clone(dst)
	// The streamer's live headers can be dst itself. The cache outcome
	// describes the final response and does not belong in an interim block.
	provisional := maps.Clone(header)
	provisional.Del(CacheHeader)
	clear(dst)
	maps.Copy(dst, provisional)
	w.WriteHeader(status)
	clear(dst)
	maps.Copy(dst, saved)
}

// Only a final response publishes the status to the cache or releases waiters.
func (rw *responseStreamer) WriteHeader(status int) {
	if isInformational(status) {
		if !rw.committed.Load() {
			writeInformational(rw.ResponseWriter, status, rw.Header())
			rw.sawInformational = true
		}
		return
	}
	waitForCommit := false
	rw.headerOnce.Do(func() {
		rw.StatusCode = status
		header := rw.Header()
		if rw.sawInformational {
			// ReverseProxy clears Header after each 1xx. X-Cache is local;
			// all other fields follow the upstream handler's final header map.
			header.Set(CacheHeader, rw.cacheStatus)
		}
		rw.responseHeader = header.Clone()
		if rw.deferHeaders {
			waitForCommit = true
		} else {
			rw.CommitHeaders()
		}
		close(rw.C)
	})
	if waitForCommit {
		// Prevent the upstream handler from changing deferred headers or
		// publishing trailer values while CommitHeaders snapshots the former.
		// It resumes as soon as invalidation and the client commit complete.
		<-rw.commitC
	}
}

// CommitHeaders makes the first status and its header snapshot observable to
// the client. Callers first complete successful-response invalidation or the
// initial staging admission decision when headers are deferred.
func (rw *responseStreamer) CommitHeaders() {
	rw.commitOnce.Do(func() {
		if rw.deferHeaders {
			dst := rw.ResponseWriter.Header()
			header := rw.responseHeader
			if rw.clientHeader != nil {
				header = rw.clientHeader
			}
			for name := range dst {
				if _, present := header[name]; !rw.retainHeader || !present {
					delete(dst, name)
				}
			}
			for name, values := range header {
				// Header.Values exposes the original value slice. Retained
				// trailer references must stay live across the deferred commit.
				if current, present := dst[name]; rw.retainHeader && present && slices.Equal(current, values) {
					continue
				}
				dst[name] = append([]string(nil), values...)
			}
		}
		rw.ResponseWriter.WriteHeader(rw.StatusCode)
		// Once the initial headers are committed, Header must expose the
		// wrapped map again. net/http handlers publish declared trailer values
		// there after their body writes complete.
		rw.committed.Store(true)
		if rw.commitC != nil {
			close(rw.commitC)
		}
	})
}

// commitStagingHeaders preserves the origin snapshot while making early
// refusals visible and arranging a writable outcome for later refusals.
func (rw *responseStreamer) commitStagingHeaders(req *http.Request, status string, admitted bool) {
	if rw.captureReady != nil {
		defer close(rw.captureReady)
	}
	if !rw.deferHeaders {
		return
	}
	rw.clientHeader = rw.responseHeader.Clone()
	if !admitted {
		status = "SKIP"
	}
	rw.clientHeader.Set(CacheHeader, status)
	rw.stagingTrailer = admitted && canConveyStaging(req, rw.StatusCode)
	if rw.stagingTrailer {
		rw.clientHeader.Add("Trailer", CacheStagingHeader)
		if req.ProtoMajor == 1 {
			// HTTP/1.1 trailers require chunked framing. Keep the origin length
			// in responseHeader so storage and subsequent hits remain unchanged.
			rw.clientHeader.Del("Content-Length")
			if strings.EqualFold(rw.clientHeader.Get("Transfer-Encoding"), "identity") {
				rw.clientHeader.Del("Transfer-Encoding")
			}
		}
	}
	rw.CommitHeaders()
	if rw.directCapture != nil && rw.directCapture.expected > 0 {
		err := http.NewResponseController(rw.ResponseWriter).Flush()
		if err == nil {
			rw.directCapture.flushFirst = true
		} else if !errors.Is(err, http.ErrNotSupported) {
			rw.deliveryErr = err
		}
	}
}

// finishStaging is called only after the upstream has finished its writes and
// trailer updates. The background Store must never write to ResponseWriter.
func (rw *responseStreamer) finishStaging(status string) {
	if rw.deferHeaders && !rw.retainHeader {
		// An origin may retain the Header map it obtained before WriteHeader.
		// Publish its trailers now that its goroutine no longer mutates that map.
		copyValidationTrailers(rw.Header(), rw.bufferedHeader, rw.responseHeader)
	}
	if rw.stagingTrailer {
		rw.Header().Set(CacheStagingHeader, status)
	}
}

// Write implements http.ResponseWriter.
//
// It calls WriteHeader(StatusOK) first, as the interface requires: "If
// WriteHeader has not yet been called, Write calls WriteHeader(http.StatusOK)
// before writing the data."
//
// Without that, an upstream handler that only calls Write -- the ordinary way
// to answer with 200 -- hung the request FOREVER. C was never closed, so
// passUpstream sat in WaitHeaders and never reached the code that drains the
// pipe, while the upstream goroutine blocked in this very call writing into a
// pipe with no reader. Every test in this package happened to call WriteHeader
// explicitly, so nothing caught it.
func (rw *responseStreamer) Write(b []byte) (int, error) {
	rw.WriteHeader(http.StatusOK)
	if rw.captureReady != nil {
		<-rw.captureReady
	}
	if rw.pendingOutput != nil {
		n, err := rw.ResponseWriter.Write(b)
		if n != len(b) && err == nil {
			err = io.ErrShortWrite
		}
		if err != nil {
			rw.deliveryErr = err
		} else {
			rw.pendingOutput.n += int64(n)
			_, _ = rw.pendingOutput.hash.Write(b[:n])
		}
		return n, err
	}
	if rw.directCapture != nil {
		// The admitted file consumes the upstream buffer during this Write.
		// A cache refusal must still allow the origin response to finish.
		if rw.deliveryErr != nil {
			return 0, rw.deliveryErr
		}
		n, err := rw.directCapture.writeClient(rw.ResponseWriter, b)
		if n != len(b) && err == nil {
			err = io.ErrShortWrite
		}
		if err != nil {
			rw.deliveryErr = err
		} else {
			rw.directCapture.append(b)
		}
		return n, err
	}
	n, err := io.MultiWriter(rw.pipeWriter, rw.ResponseWriter).Write(b)
	if rw.captureReady != nil && err != nil {
		rw.deliveryErr = err
	}
	return n, err
}

// Close finishes the upstream response.
//
// It signals the headers too, for the same reason Write does: a handler that
// returns without writing anything at all still produced a 200, exactly as
// net/http would send one, and WaitHeaders would otherwise block on a response
// that is never coming.
func (rw *responseStreamer) Close() error {
	rw.WriteHeader(http.StatusOK)
	return rw.pipeWriter.Close()
}

// NextReader returns a reader for the response body (reads from the same pipe that upstream writes to).
func (rw *responseStreamer) NextReader() (io.ReadCloser, error) {
	return rw.pipeReader, nil
}

// Resource returns a copy of the responseStreamer as a Resource object
func (rw *responseStreamer) Resource() *Resource {
	b, err := io.ReadAll(rw.pipeReader)
	header := rw.responseHeader
	if header == nil {
		header = rw.Header().Clone()
	}
	if err != nil {
		return &Resource{
			header:         header,
			statusCode:     rw.StatusCode,
			ReadSeekCloser: errReadSeekCloser{err},
		}
	}
	return NewResourceBytes(rw.StatusCode, b, header)
}

type errReadSeekCloser struct {
	err error
}

func (e errReadSeekCloser) Error() string {
	return e.err.Error()
}
func (e errReadSeekCloser) Close() error                       { return e.err }
func (e errReadSeekCloser) Read(_ []byte) (int, error)         { return 0, e.err }
func (e errReadSeekCloser) Seek(_ int64, _ int) (int64, error) { return 0, e.err }
