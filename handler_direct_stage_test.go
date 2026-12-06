package httpcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func directHandlerCache(t *testing.T, limit int64) (ExtendedCache, *featureBudget, string) {
	t.Helper()
	budget := &featureBudget{limit: limit}
	c, dir := directHandlerCacheWithBudget(t, budget)
	return c, budget, dir
}

func directHandlerCacheWithBudget(t *testing.T, budget StagingBudget) (ExtendedCache, string) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("direct publication requires a supported native disk cache")
	}
	dir := t.TempDir()
	c, err := NewDiskCacheWithConfig(dir, &CacheConfig{DirectStage: true, Integrity: IntegritySHA256, StagingBudget: budget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, dir
}

func TestHandlerDirectStageCapturesCompleteSingleKey(t *testing.T) {
	const payload = "package bytes"
	for _, tc := range []struct {
		name   string
		enable bool
		length int
		vary   string
		limit  int64
		cache  bool
		kinds  []StageKind
	}{
		{"opt-in", true, len(payload), "", 8192, true, []StageKind{StageHandlerBody, StageCacheHeader}},
		{"handler-default-off", false, len(payload), "", 8192, true, []StageKind{StageHandlerBody, StageCacheBody, StageCacheHeader}},
		{"short", true, len(payload) + 1, "", 8192, false, []StageKind{StageHandlerBody}},
		{"long", true, len(payload) - 1, "", 8192, false, []StageKind{StageHandlerBody}},
		{"staging-refusal", true, len(payload), "", 1, false, []StageKind{StageHandlerBody}},
		{"publication-refusal", true, len(payload), "", int64(len(payload)), false, []StageKind{StageHandlerBody, StageCacheHeader}},
		{"vary", true, len(payload), "Accept-Language", 8192, true, []StageKind{StageHandlerBody, StageCacheBody, StageCacheHeader, StageCacheBody, StageCacheHeader}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, budget, dir := directHandlerCache(t, tc.limit)
			up := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Cache-Control", "max-age=3600")
				w.Header().Set("Content-Length", strconv.Itoa(tc.length))
				if tc.vary != "" {
					w.Header().Set("Vary", tc.vary)
				}
				_, _ = io.WriteString(w, payload)
			})
			h := NewHandlerWithOptions(c, up, &HandlerOptions{DirectStage: tc.enable, StagingBudget: budget, TempDir: dir})
			req := httptest.NewRequest(http.MethodGet, "http://mirror.test/item", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			h.writes.Wait()
			if rec.Code != http.StatusOK || rec.Body.String() != payload {
				t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
			}
			checkDirectHandlerEntry(t, c, req, tc.cache, payload)
			budget.assertReleased(t)
			if !slices.Equal(budget.kinds, tc.kinds) {
				t.Fatalf("stage kinds = %v, want %v", budget.kinds, tc.kinds)
			}
		})
	}
}

type verifiedStageTransport func(*http.Request) (*http.Response, error)

func (f verifiedStageTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestHandlerAdoptsOnlySelectedVerifiedResponse(t *testing.T) {
	const payload, other = "verified", "modified"
	const verification StageKind = "test-verification"
	for _, tc := range []struct {
		name       string
		forwarded  string
		selectBody bool
		replace    bool
		allowCache bool
		cache      bool
		kinds      []StageKind
	}{
		{"selected", payload, true, false, true, true, []StageKind{verification, StageCacheHeader}},
		{"equal-size-transformation", other, true, false, true, false, []StageKind{verification}},
		{"truncated", "v", true, false, true, false, []StageKind{verification}},
		{"replaced-response", other, true, true, true, true, []StageKind{verification, StageHandlerBody, StageCacheHeader}},
		{"not-selected", payload, false, false, true, true, []StageKind{verification, StageHandlerBody, StageCacheHeader}},
		{"uncacheable", payload, true, false, false, false, []StageKind{verification}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, budget, dir := directHandlerCache(t, 8192)
			proxy := &httputil.ReverseProxy{
				Rewrite: func(*httputil.ProxyRequest) {},
				Transport: verifiedStageTransport(func(req *http.Request) (*http.Response, error) {
					stage, err := NewResponseStage(req.Context(), dir, verification)
					if err != nil {
						return nil, err
					}
					defer func() { _ = stage.Close() }()
					if _, err = io.WriteString(stage, payload); err != nil {
						return nil, err
					}
					body, err := stage.Seal()
					if err != nil {
						return nil, err
					}
					reader, err := body.OpenReader()
					if err != nil {
						_ = body.Close()
						return nil, err
					}
					res := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: reader, Request: req}
					if !OfferResponseStage(req.Context(), res, body) {
						_ = reader.Close()
						_ = body.Close()
						return nil, errors.New("verified stage was rejected")
					}
					if tc.replace {
						different := *res
						res = &different
					}
					return res, nil
				}),
				ModifyResponse: func(res *http.Response) error {
					if tc.forwarded != payload {
						_ = res.Body.Close()
						res.Body = io.NopCloser(strings.NewReader(tc.forwarded))
					}
					res.Header.Set("Content-Length", strconv.Itoa(len(tc.forwarded)))
					res.Header.Set("Cache-Control", "no-store")
					if tc.allowCache {
						res.Header.Set("Cache-Control", "max-age=3600")
					}
					if tc.selectBody {
						SelectResponseStage(res.Request.Context(), res)
					}
					return nil
				},
			}
			h := NewHandlerWithOptions(c, proxy, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
			req := httptest.NewRequest(http.MethodGet, "http://mirror.test/item", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			h.writes.Wait()
			if rec.Code != http.StatusOK || rec.Body.String() != tc.forwarded {
				t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
			}
			checkDirectHandlerEntry(t, c, req, tc.cache, tc.forwarded)
			budget.assertReleased(t)
			if !slices.Equal(budget.kinds, tc.kinds) {
				t.Fatalf("stage kinds = %v, want %v", budget.kinds, tc.kinds)
			}
		})
	}
}

func checkDirectHandlerEntry(t *testing.T, c ExtendedCache, req *http.Request, cached bool, want string) {
	t.Helper()
	if cached {
		integrityFeatureBody(t, c, NewRequestKey(req).String(), want)
		return
	}
	res, err := c.Retrieve(NewRequestKey(req).String())
	if res != nil {
		_ = res.Close()
	}
	if !errors.Is(err, ErrNotFoundInCache) {
		t.Fatalf("unwanted entry: %v", err)
	}
}

func TestResponseStageRequestIsolation(t *testing.T) {
	c, budget, dir := directHandlerCache(t, 8192)
	if _, err := NewResponseStage(context.Background(), dir, StageHandlerBody); !errors.Is(err, ErrDirectStageUnavailable) {
		t.Fatalf("stage without a handler: %v", err)
	}
	first := &responseStageSlot{provider: c.(DirectStageProvider), budget: budget}
	firstCtx := context.WithValue(context.Background(), responseStageKey{}, first)
	second := &responseStageSlot{provider: c.(DirectStageProvider), budget: budget}
	secondCtx := context.WithValue(context.Background(), responseStageKey{}, second)
	stage, err := NewResponseStage(firstCtx, dir, StageHandlerBody)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.Close() }()
	body, err := stage.Seal()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	if OfferResponseStage(secondCtx, new(http.Response), body) {
		t.Fatal("stage from another request was accepted")
	}
	first.take()
	if OfferResponseStage(firstCtx, new(http.Response), body) {
		t.Fatal("stage offered after final headers was accepted")
	}
	if _, err := NewResponseStage(firstCtx, dir, StageHandlerBody); !errors.Is(err, ErrDirectStageUnavailable) {
		t.Fatalf("late spool: %v", err)
	}
}

type directDeliveryWriter struct {
	*httptest.ResponseRecorder
	first chan struct{}
	fail  bool
}

func (w *directDeliveryWriter) Write(p []byte) (int, error) {
	if w.first != nil {
		close(w.first)
		w.first = nil
	}
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func TestDirectCaptureStreamsBeforeCompletionAndHonorsInvalidation(t *testing.T) {
	c, budget, dir := directHandlerCache(t, 8192)
	first, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	req := httptest.NewRequest(http.MethodGet, "http://mirror.test/racing", nil)
	w := &directDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), first: first}
	up := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "6")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = io.WriteString(w, "old")
		<-release
		_, _ = io.WriteString(w, "est")
	})
	h := NewHandlerWithOptions(c, up, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
	go func() {
		h.ServeHTTP(w, req)
		close(done)
	}()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		close(release)
		<-done
		t.Fatal("handler waited for the full origin body")
	}
	c.Invalidate(NewRequestKey(req).String())
	close(release)
	<-done
	h.writes.Wait()
	if w.Body.String() != "oldest" {
		t.Fatalf("origin response = %q", w.Body.String())
	}
	checkDirectHandlerEntry(t, c, req, false, "")
	budget.assertReleased(t)
}

func TestDirectCaptureRejectsFailedDownstreamWrite(t *testing.T) {
	c, budget, dir := directHandlerCache(t, 8192)
	req := httptest.NewRequest(http.MethodGet, "http://mirror.test/aborted", nil)
	up := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "3")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = io.WriteString(w, "all")
	})
	h := NewHandlerWithOptions(c, up, &HandlerOptions{DirectStage: true, StagingBudget: budget, TempDir: dir})
	h.ServeHTTP(&directDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), fail: true}, req)
	h.writes.Wait()
	checkDirectHandlerEntry(t, c, req, false, "")
	budget.assertReleased(t)
}

type emptyDirectProvider struct{ ExtendedCache }

func (emptyDirectProvider) NewDirectStage(context.Context, string, StageKind, StagingBudget) (*DirectStage, error) {
	return nil, nil
}

func TestMissingDirectStageInForwardingCache(t *testing.T) {
	c, budget, dir := directHandlerCache(t, 8192)
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := NewResponseStage(r.Context(), dir, StageHandlerBody); !errors.Is(err, ErrDirectStageUnavailable) {
			t.Errorf("transport stage error = %v", err)
		}
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = io.WriteString(w, "plain")
	})
	h := NewHandlerWithOptions(emptyDirectProvider{c}, up, &HandlerOptions{DirectStage: true, TempDir: dir, StagingBudget: budget})
	req := httptest.NewRequest(http.MethodGet, "http://mirror.test/fallback", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	h.writes.Wait()
	checkDirectHandlerEntry(t, c, req, true, "plain")
	budget.assertReleased(t)
}
