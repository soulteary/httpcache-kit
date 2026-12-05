package httpcache

import (
	"errors"
	"net/http"
)

// RequestLookupOptions describes an HTTP lookup. FullGET is a delivery hint
// for unconditional whole-body GETs. Discovery means the resource may instead
// supply the Vary policy for a subsequent lookup. Recheck suppresses native
// access counters during coordinated fill retries.
type RequestLookupOptions struct {
	Recheck   bool
	FullGET   bool
	Discovery bool
}

// RequestCache is an optional request-aware form of Retrieve. The returned
// resource must satisfy the same verification, staleness and ownership rules.
type RequestCache interface {
	RetrieveForRequest(key string, options RequestLookupOptions) (*Resource, error)
}

func (c *cache) RetrieveForRequest(key string, options RequestLookupOptions) (*Resource, error) {
	return c.retrieveForLookup(key, !options.Recheck, options.FullGET, options.Discovery)
}

// VaryMetadata identifies a stored discovery record. It cannot serve a
// response or freshen a generation. Wrappers may inspect HasSetCookie,
// ContentLength and BodySize to enforce their ordinary retrieval policy.
type VaryMetadata struct {
	Vary                        string
	HasSetCookie                bool
	ContentLength               string
	BodySize                    int64
	Stale                       bool
	privateExpiry, sharedExpiry bool
	fingerprint                 string
}

// ErrVaryChanged means the candidate was selected from an obsolete discovery
// record. No access was counted and no Resource was returned.
var ErrVaryChanged = errors.New("Vary discovery record changed")

// VaryMetadataCache is an optional alternative to retrieving a discovery
// body. ProbeVary is uncounted. A nil result selects ordinary retrieval.
// RetrieveVary validates the base generation and selects the variant in the
// same publication interval, preserving access counts and LRU behavior for
// both keys. The handler uses this capability with caches that expose StaleAt.
type VaryMetadataCache interface {
	ProbeVary(baseKey string) (*VaryMetadata, error)
	RetrieveVary(baseKey, variantKey string, meta *VaryMetadata, options RequestLookupOptions) (*Resource, error)
}

func (c *cache) ProbeVary(key string) (*VaryMetadata, error) {
	// Generic VFS cannot make an atomic pair of generation observations across
	// separate instances. Legacy headers have no independent checksum.
	if c.diskRoot == "" || c.config.Integrity != IntegritySHA256 {
		return nil, nil
	}
	c.cleanupMu.RLock()
	defer c.cleanupMu.RUnlock()
	c.publishMu.RLock()
	defer c.publishMu.RUnlock()
	h, at, meta, err := c.readHeaderRecord(headerPrefix+formatPrefix+hashKey(key), key)
	if err != nil || meta == nil {
		// Ordinary retrieval owns misses, corruption cleanup, and error reporting.
		return nil, nil
	}
	vary := combinedHeaderValues(h.Header, "Vary")
	if vary == "" || varyWildcard(vary) {
		return nil, nil
	}
	res := Resource{header: h.Header}
	staleAt, marked := c.StaleAt(key)
	return &VaryMetadata{
		Vary: vary, HasSetCookie: len(h.Header.Values("Set-Cookie")) > 0,
		ContentLength: h.Header.Get("Content-Length"), BodySize: meta.Size,
		Stale:         marked && !at.After(staleAt),
		privateExpiry: res.hasExplicitExpiration(false), sharedExpiry: res.hasExplicitExpiration(true),
		fingerprint: meta.fingerprint,
	}, nil
}

func (c *cache) RetrieveVary(base, variant string, observed *VaryMetadata, options RequestLookupOptions) (*Resource, error) {
	if observed == nil || observed.fingerprint == "" || c.diskRoot == "" || c.config.Integrity != IntegritySHA256 {
		return nil, ErrVaryChanged
	}
	c.cleanupMu.RLock()
	c.publishMu.RLock()
	res, err := c.retrievePublishedVary(base, variant, observed, options)
	c.publishMu.RUnlock()
	c.cleanupMu.RUnlock()
	return res, c.integrityResult(variant, err, !options.Recheck)
}

func (c *cache) retrievePublishedVary(base, variant string, observed *VaryMetadata, options RequestLookupOptions) (*Resource, error) {
	hash := hashKey(base)
	_, _, current, err := c.readHeaderRecord(headerPrefix+formatPrefix+hash, base)
	if err != nil || current == nil || current.fingerprint != observed.fingerprint {
		return nil, ErrVaryChanged
	}
	// The discovery body still has to exist at its recorded length. A full
	// retrieve handles damaged or incomplete publication using normal accounting.
	info, err := c.fs.Stat(bodyPrefix + formatPrefix + hash)
	if err != nil || !info.Mode().IsRegular() || info.Size() != current.Size {
		return nil, ErrVaryChanged
	}
	c.touchEntry(hash)
	if !options.Recheck {
		c.recordHit()
	}
	res, err := c.retrievePublished(variant, !options.Recheck, options.FullGET, false)
	if err != nil {
		return nil, err
	}
	if !sameVaryFields(observed.Vary, combinedHeaderValues(res.Header(), "Vary")) {
		_ = res.Close()
		return nil, ErrNotFoundInCache
	}
	if at, marked := c.StaleAt(base); marked && !res.StoredAfter(at) {
		res.MarkStale()
	}
	return res, nil
}

type lookupBase struct {
	resource *Resource
	metadata *VaryMetadata
}

func (b lookupBase) explicitExpiration(shared bool) bool {
	if b.metadata == nil {
		return b.resource.hasExplicitExpiration(shared)
	}
	if shared {
		return b.metadata.sharedExpiry
	}
	return b.metadata.privateExpiry
}

func (h *Handler) lookupBase(req *cacheRequest, metadata VaryMetadataCache, retrieve func(string) (*Resource, error), skipHEAD bool) (lookupBase, Key, error) {
	req.discoveryKey, req.servedKey = "", ""
	fetch := func(key string) (lookupBase, error) {
		if metadata != nil {
			meta, err := metadata.ProbeVary(key)
			if err != nil || meta != nil {
				return lookupBase{metadata: meta}, err
			}
		}
		res, err := retrieve(key)
		return lookupBase{resource: res}, err
	}
	key := req.Key
	var base lookupBase
	err := ErrNotFoundInCache
	if !skipHEAD {
		base, err = fetch(key.String())
	}
	if err == ErrNotFoundInCache && req.Method == http.MethodHead {
		key = req.Key.ForMethod(http.MethodGet)
		base, err = fetch(key.String())
		if err != nil {
			return lookupBase{}, key, err
		}
		if !base.explicitExpiration(h.Shared) || !req.isCacheable() {
			if base.resource != nil {
				_ = base.resource.Close()
			} else {
				// Retain strict verification, LRU, and access counts for rejected fallback.
				res, retrievalErr := retrieve(key.String())
				if retrievalErr != nil {
					return lookupBase{}, key, retrievalErr
				}
				_ = res.Close()
			}
			return lookupBase{}, key, ErrNotFoundInCache
		}
		h.debugf("using cached GET request for serving HEAD")
		req.servedKey = key.String()
	}
	if err == nil {
		req.discoveryKey = key.String()
	}
	return base, key, err
}

func (h *Handler) requestRetriever(options RequestLookupOptions) func(string) (*Resource, error) {
	if cache, ok := h.cache.(RequestCache); ok {
		return h.generationRetriever(func(key string) (*Resource, error) { return cache.RetrieveForRequest(key, options) })
	}
	retrieve := h.cache.Retrieve
	if options.Recheck {
		if cache, ok := h.cache.(cacheRechecker); ok {
			retrieve = cache.RetrieveForRecheck
		} else if cache, ok := h.cache.(coordinationRetriever); ok {
			retrieve = cache.retrieveUncounted
		}
	}
	return h.generationRetriever(retrieve)
}

func (h *Handler) lookupRequest(req *cacheRequest, recheck bool) (*Resource, error) {
	options := RequestLookupOptions{Recheck: recheck, FullGET: unconditionalFullGET(req.Request)}
	selected := h.requestRetriever(options)
	options.Discovery = true
	discovery := h.requestRetriever(options)
	var metadata VaryMetadataCache
	if _, ok := h.cache.(staleAtChecker); ok && h.varyMetadataLookup {
		metadata, _ = h.cache.(VaryMetadataCache)
	}
	skipHEAD := false
	for {
		base, key, err := h.lookupBase(req, metadata, discovery, skipHEAD)
		if err != nil {
			return base.resource, err
		}
		if meta := base.metadata; meta != nil {
			variant := key.Vary(meta.Vary, req.Request).String()
			options.Discovery = false
			res, err := metadata.RetrieveVary(key.String(), variant, meta, options)
			if errors.Is(err, ErrVaryChanged) {
				// One ordinary lookup against the new generation, including a possible
				// change to/from Vary or a different set of selecting fields.
				metadata = nil
				// A HEAD miss was already recorded before the GET fallback.
				skipHEAD = req.Method == http.MethodHead && key.method == http.MethodGet
				continue
			}
			if err == nil {
				h.markInvalidatedResource(res, variant, key.String(), meta.Stale)
				req.servedKey = variant
			}
			return res, err
		}
		h.markInvalidatedResource(base.resource, key.String(), key.String(), false)
		if vary := combinedHeaderValues(base.resource.Header(), "Vary"); vary != "" {
			return h.lookupVaryResource(req, base.resource, key, vary, selected)
		}
		return base.resource, nil
	}
}

func unconditionalFullGET(r *http.Request) bool {
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || len(r.Trailer) != 0 || (r.Body != nil && r.Body != http.NoBody) {
		return false
	}
	for _, name := range [...]string{"Range", "If-Match", "If-None-Match", "If-Range", "If-Modified-Since", "If-Unmodified-Since"} {
		if r.Header.Get(name) != "" {
			return false
		}
	}
	return true
}
