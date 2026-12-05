package httpcache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// ReverseProxy clears its writer's header map after forwarding each 1xx.
func TestEarlyHintsThroughReverseProxy(t *testing.T) {
	for _, budgeted := range []bool{false, true} {
		t.Run(stringBool(budgeted), func(t *testing.T) {
			var calls atomic.Int64
			acknowledged := make(chan struct{}, 2)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				for _, link := range []string{"</one>", "</two>"} {
					w.Header().Set("Link", link)
					w.Header().Set("X-Hint-Only", "provisional")
					w.Header().Set("Cache-Control", "no-store")
					w.WriteHeader(http.StatusEarlyHints)
					select {
					case <-acknowledged:
					case <-r.Context().Done():
						return
					}
				}
				clear(w.Header())
				w.Header().Set("Cache-Control", "public, max-age=3600")
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("X-Shared", "origin")
				if r.URL.Path == "/stale" && r.Header.Get("If-None-Match") == `"v1"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				if r.URL.Path == "/stale" {
					w.Header().Set("Cache-Control", "max-age=0")
				}
				_, _ = io.WriteString(w, "package")
			}))
			t.Cleanup(origin.Close)
			target, err := url.Parse(origin.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(target)
			opts := &HandlerOptions{}
			if budgeted {
				opts.StagingBudget = &featureBudget{limit: 1 << 20}
			}
			cache := NewMemoryCacheWithConfig(DefaultCacheConfig().WithCleanupInterval(0))
			h := NewHandlerWithOptions(cache, proxy, opts)
			done := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Outer", "local")
				w.Header().Set("X-Shared", "outer")
				h.ServeHTTP(w, r)
				done <- struct{}{}
			}))
			t.Cleanup(func() {
				server.Close()
				h.writes.Wait()
				_ = cache.Close()
			})
			client := server.Client()
			client.Timeout = 3 * time.Second
			request := func(method, path, cc, outcome string, originCalls int64, wantHints bool) {
				t.Helper()
				var links []string
				trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, hdr textproto.MIMEHeader) error {
					if code != http.StatusEarlyHints || hdr.Get("X-Hint-Only") != "provisional" || hdr.Get(CacheHeader) != "" {
						t.Errorf("informational response: status %d, headers %v", code, hdr)
					}
					links = append(links, hdr.Get("Link"))
					acknowledged <- struct{}{}
					return nil
				}}
				req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), method, server.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				if cc != "" {
					req.Header.Set("Cache-Control", cc)
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				<-done
				h.writes.Wait()
				if err != nil || res.StatusCode != http.StatusOK || string(body) != "package" ||
					res.Header.Get(CacheHeader) != outcome ||
					res.Header.Get("Link") != "" || res.Header.Get("X-Hint-Only") != "" {
					t.Fatalf("%s %s: status %d, body %q, headers %v, error %v", method, path, res.StatusCode, body, res.Header, err)
				}
				if outcome != "HIT" && (res.Header.Get("X-Outer") != "" || !slices.Equal(res.Header.Values("X-Shared"), []string{"origin"})) {
					t.Fatalf("%s %s: overlapping header %v", method, path, res.Header.Values("X-Shared"))
				}
				var expected []string
				if wantHints {
					expected = []string{"</one>", "</two>"}
				}
				if !slices.Equal(links, expected) || calls.Load() != originCalls {
					t.Fatalf("%s %s: links %v, origin calls %d; want %v, %d", method, path, links, calls.Load(), expected, originCalls)
				}
			}
			request("GET", "/package", "", "MISS", 1, true)
			request("GET", "/package", "", "HIT", 1, false)
			request("GET", "/package", "no-store", "SKIP", 2, true)
			request("POST", "/mutation", "", "SKIP", 3, true)
			request("GET", "/stale", "", "MISS", 4, true)
			request("GET", "/stale", "", "HIT", 5, true)
			request("GET", "/stale", "", "HIT", 5, false)
		})
	}
}

type informationalWriter struct {
	*httptest.ResponseRecorder
	codes []int
}

func (w *informationalWriter) WriteHeader(code int) {
	w.codes = append(w.codes, code)
}

func TestStreamerKeepsSwitchingProtocolsFinal(t *testing.T) {
	wire := &informationalWriter{ResponseRecorder: httptest.NewRecorder()}
	wire.Header().Set("X-Outer", "local")
	stream, err := newResponseStreamer(wire, "SKIP")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.pipeReader.Close() }()
	defer func() { _ = stream.Close() }()
	stream.Header().Set("X-Hint-Only", "provisional")
	stream.WriteHeader(http.StatusEarlyHints)
	select {
	case <-stream.C:
		t.Fatal("informational status released the final-header waiter")
	default:
	}
	clear(stream.Header())
	stream.WriteHeader(http.StatusSwitchingProtocols)
	stream.WriteHeader(http.StatusEarlyHints)
	stream.WriteHeader(http.StatusOK)
	if !slices.Equal(wire.codes, []int{103, 101}) || stream.StatusCode != http.StatusSwitchingProtocols ||
		stream.responseHeader.Get("X-Outer") != "" || stream.responseHeader.Get(CacheHeader) != "SKIP" ||
		stream.responseHeader.Get("X-Hint-Only") != "" {
		t.Fatalf("writes %v, final status %d, headers %v", wire.codes, stream.StatusCode, stream.responseHeader)
	}
}

func TestEarlyHintsDeletedHeaderDoesNotEnterCache(t *testing.T) {
	cache := NewMemoryCacheWithConfig(DefaultCacheConfig().WithCleanupInterval(0))
	var calls atomic.Int64
	h := NewHandler(cache, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("X-Per-Request")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = io.WriteString(w, "package")
	}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Per-Request") != "" {
			w.Header().Set("X-Per-Request", "first client")
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		server.Close()
		h.writes.Wait()
		_ = cache.Close()
	})
	for _, outcome := range []string{"MISS", "HIT"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/package", nil)
		if err != nil {
			t.Fatal(err)
		}
		if outcome == "MISS" {
			req.Header.Set("X-Per-Request", "first client")
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || string(b) != "package" ||
			res.Header.Get(CacheHeader) != outcome || res.Header.Get("X-Per-Request") != "" || calls.Load() != 1 {
			t.Fatalf("want %s, got headers %v, body %q, origin calls %d, error %v", outcome, res.Header, b, calls.Load(), err)
		}
	}
}
