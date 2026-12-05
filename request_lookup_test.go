package httpcache

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func varyLookupRequest(t *testing.T, method string) *cacheRequest {
	t.Helper()
	r := httptest.NewRequest(method, "http://cache.example/package", nil)
	r.Header.Set("Accept-Language", "en")
	req, err := newCacheRequest(r)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func storeLookupVariant(t *testing.T, c Cache, req *cacheRequest, field, body string) string {
	t.Helper()
	resource := integrityFeatureResource(body)
	resource.Header().Set("Vary", field)
	variant := req.Key.Vary(field, req.Request).String()
	if err := c.Store(resource, req.Key.String(), variant); err != nil {
		t.Fatal(err)
	}
	return variant
}

func TestVaryDiscoveryVerifiesSelectedBody(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			cache := integrityFeatureCache(t, dir, IntegritySHA256)
			get := varyLookupRequest(t, http.MethodGet)
			variant := storeLookupVariant(t, cache, get, "Accept-Language", "English")
			other := varyLookupRequest(t, http.MethodGet)
			other.Header.Set("Accept-Language", "fr")
			storeLookupVariant(t, cache, other, "Accept-Language", "Francais")
			if err := os.WriteFile(integrityFeaturePath(dir, bodyPrefix, get.Key.String()), []byte("bad-base"), 0600); err != nil {
				t.Fatal(err)
			}
			handler := NewHandlerWithOptions(cache, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: true})
			for _, quiet := range []bool{false, true} {
				r := varyLookupRequest(t, method)
				before := cache.Stats()
				resource, err := handler.lookupRequest(r, quiet)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(resource)
				_ = resource.Close()
				if err != nil || string(data) != "English" || r.servedKey != variant {
					t.Fatalf("selected %q, key %q: %v", data, r.servedKey, err)
				}
				hits, misses := int64(2), int64(0)
				if method == http.MethodHead {
					misses = 1
				}
				if quiet {
					hits, misses = 0, 0
				}
				after := cache.Stats()
				if after.HitCount-before.HitCount != hits || after.MissCount-before.MissCount != misses {
					t.Fatalf("unexpected hits/misses: before=%+v after=%+v", before, after)
				}
			}
			if err := os.WriteFile(integrityFeaturePath(dir, bodyPrefix, variant), []byte("damaged"), 0600); err != nil {
				t.Fatal(err)
			}
			r := varyLookupRequest(t, method)
			if result, err := handler.lookup(r); result != nil || !errors.Is(err, ErrNotFoundInCache) {
				t.Fatalf("damaged selected body: %v %v", result, err)
			}
		})
	}
}

func TestVaryDiscoveryRejectsChangedMetadata(t *testing.T) {
	dir := t.TempDir()
	cache := integrityFeatureCache(t, dir, IntegritySHA256)
	vc := cache.(VaryMetadataCache)
	r := varyLookupRequest(t, http.MethodGet)
	key := r.Key.String()
	variant := storeLookupVariant(t, cache, r, "Accept-Language", "before")
	meta, err := vc.ProbeVary(key)
	if err != nil || meta == nil || meta.BodySize != 6 || meta.ContentLength != "6" {
		t.Fatalf("discovery %+v: %v", meta, err)
	}
	finished := make(chan error, 1)
	go func() { finished <- cache.Store(integrityFeatureResource("replacement"), key) }()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	before := cache.Stats()
	if res, err := vc.RetrieveVary(key, variant, meta, RequestLookupOptions{}); res != nil || !errors.Is(err, ErrVaryChanged) {
		t.Fatalf("old discovery: %v, %v", res, err)
	}
	after := cache.Stats()
	if before.HitCount != after.HitCount || before.MissCount != after.MissCount {
		t.Fatal("obsolete discovery recorded as access")
	}
	meta, err = vc.ProbeVary(key)
	if meta != nil || err != nil {
		t.Fatalf("unvaried replacement returned as metadata: %+v %v", meta, err)
	}
	storeLookupVariant(t, cache, r, "Accept-Language", "body")
	path := integrityFeaturePath(dir, headerPrefix, key)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Replace(b, []byte("Vary: Accept-Language"), []byte("Vary: Accept-Encoding"), 1)
	if bytes.Equal(b, bad) {
		t.Fatal("missing selecting field")
	}
	if err := os.WriteFile(path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithOptions(cache, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: true})
	if res, err := h.lookup(r); res != nil || !errors.Is(err, ErrNotFoundInCache) {
		t.Fatalf("damaged metadata: %v, %v", res, err)
	}
}

type changingVaryCache struct {
	ExtendedCache
	VaryMetadataCache
	changed bool
	replace func()
}

func (c *changingVaryCache) StaleAt(key string) (time.Time, bool) {
	return c.ExtendedCache.(staleAtChecker).StaleAt(key)
}
func (c *changingVaryCache) RetrieveVary(base, variant string, m *VaryMetadata, o RequestLookupOptions) (*Resource, error) {
	if !c.changed {
		c.changed = true
		c.replace()
	}
	return c.VaryMetadataCache.RetrieveVary(base, variant, m, o)
}
func TestVaryDiscoveryRestartsSelection(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			cache := integrityFeatureCache(t, t.TempDir(), IntegritySHA256)
			r := varyLookupRequest(t, http.MethodGet)
			storeLookupVariant(t, cache, r, "Accept-Encoding", "prior encoding")
			storeLookupVariant(t, cache, r, "Accept-Language", "original")
			c := &changingVaryCache{ExtendedCache: cache, VaryMetadataCache: cache.(VaryMetadataCache)}
			c.replace = func() { storeLookupVariant(t, cache, r, "Accept-Encoding", "replacement") }
			h := NewHandlerWithOptions(c, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: true})
			before := cache.Stats()
			res, err := h.lookup(varyLookupRequest(t, method))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			data, err := io.ReadAll(res)
			if err != nil || string(data) != "replacement" {
				t.Fatalf("selected %q, %v", data, err)
			}
			wantMiss := int64(0)
			if method == http.MethodHead {
				wantMiss = 1
			}
			if after := cache.Stats(); after.HitCount-before.HitCount != 2 || after.MissCount-before.MissCount != wantMiss {
				t.Fatal("duplicate access counted on policy change")
			}
		})
	}
}

func TestVaryDiscoveryDisabledAndUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   IntegrityMode
		enable bool
	}{{"handler default", IntegritySHA256, false}, {"legacy disk", IntegrityDisabled, true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cache := integrityFeatureCache(t, dir, tc.mode)
			r := varyLookupRequest(t, http.MethodGet)
			storeLookupVariant(t, cache, r, "Accept-Language", "body")
			if err := os.Remove(integrityFeaturePath(dir, bodyPrefix, r.Key.String())); err != nil {
				t.Fatal(err)
			}
			h := NewHandlerWithOptions(cache, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: tc.enable})
			if res, err := h.lookup(r); res != nil || !errors.Is(err, ErrNotFoundInCache) {
				t.Fatalf("strict fallback returned %v %v", res, err)
			}
		})
	}
}

func TestVaryDiscoveryHeadRequiresExplicitGETExpiration(t *testing.T) {
	dir := t.TempDir()
	cache := integrityFeatureCache(t, dir, IntegritySHA256)
	r := varyLookupRequest(t, http.MethodGet)
	res := integrityFeatureResource("English")
	res.Header().Set("Vary", "Accept-Language")
	res.Header().Del("Cache-Control")
	if err := cache.Store(res, r.Key.String(), r.Key.Vary("Accept-Language", r.Request).String()); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithOptions(cache, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: true})
	if res, err := h.lookup(varyLookupRequest(t, http.MethodHead)); res != nil || !errors.Is(err, ErrNotFoundInCache) {
		t.Fatalf("unexpected HEAD fallback: %v %v", res, err)
	}
}

func TestVaryDiscoveryRequiresCompleteBase(t *testing.T) {
	for _, body := range []string{"", "short", "extra-long"} {
		name := body
		if name == "" {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			c := integrityFeatureCache(t, dir, IntegritySHA256)
			r := varyLookupRequest(t, http.MethodGet)
			storeLookupVariant(t, c, r, "Accept-Language", "original")
			path := integrityFeaturePath(dir, bodyPrefix, r.Key.String())
			var err error
			if body == "" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte(body), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := c.Stats()
			h := NewHandlerWithOptions(c, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: true})
			if res, err := h.lookup(r); res != nil || !errors.Is(err, ErrNotFoundInCache) {
				t.Fatalf("invalid discovery body: %v %v", res, err)
			}
			if after := c.Stats(); after.HitCount != before.HitCount || after.MissCount != before.MissCount+1 {
				t.Fatal("expected one base miss and no variant access")
			}
		})
	}
}

func TestVaryDiscoveryChecksSelectedPolicyAndBaseInvalidation(t *testing.T) {
	cache := integrityFeatureCache(t, t.TempDir(), IntegritySHA256)
	r := varyLookupRequest(t, http.MethodGet)
	key := r.Key.String()
	variant := storeLookupVariant(t, cache, r, "Accept-Language", "initial")
	vc := cache.(VaryMetadataCache)
	meta, err := vc.ProbeVary(key)
	if err != nil || meta == nil || meta.Stale {
		t.Fatalf("initial probe: %v %v", meta, err)
	}
	cache.Invalidate(key)
	selected, err := vc.RetrieveVary(key, variant, meta, RequestLookupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !selected.IsStale() {
		t.Fatal("generation invalidated after discovery was fresh")
	}
	_ = selected.Close()
	wrong := integrityFeatureResource("other")
	wrong.Header().Set("Vary", "Accept-Encoding")
	wrong.RequestTime = Clock()
	if err := cache.Store(wrong, variant); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithOptions(cache, http.NotFoundHandler(), &HandlerOptions{VaryMetadataLookup: true})
	if res, err := h.lookup(r); res != nil || !errors.Is(err, ErrNotFoundInCache) {
		t.Fatalf("inconsistent selected policy: %v %v", res, err)
	}
}
