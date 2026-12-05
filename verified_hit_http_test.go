package httpcache

import (
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestVerifiedHitHTTP(t *testing.T) {
	const payload = "0123456789abcdef"
	for _, mode := range []struct {
		name string
		vary bool
	}{{"plain", false}, {"vary", true}} {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			c, err := NewDiskCacheWithConfig(dir, &CacheConfig{
				Integrity: IntegritySHA256, VerifiedSnapshotMaxBytes: 1024, VerifiedSnapshotBudgetBytes: 4096,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			req := httptest.NewRequest(http.MethodGet, "/packages/a.deb", nil)
			req.Header.Set("Accept-Language", "en")
			key := NewRequestKey(req)
			servedKey := key.String()
			keys := []string{servedKey}
			resource := integrityFeatureResource(payload)
			if mode.vary {
				resource.Header().Set("Vary", "Accept-Language")
				servedKey = key.Vary("Accept-Language", req).String()
				keys = append(keys, servedKey)
			}
			if err := c.Store(resource, keys...); err != nil {
				t.Fatal(err)
			}
			upstreamCalls := 0
			originUnavailable := false
			h := NewHandlerWithOptions(c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamCalls++
				if originUnavailable {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Etag", `"integrity-v1"`)
				http.ServeContent(w, r, "", time.Time{}, strings.NewReader(payload))
			}), &HandlerOptions{VaryMetadataLookup: mode.vary})
			t.Cleanup(h.writes.Wait)
			for _, tc := range []struct {
				name, method, rangeValue, condition, value string
				status                                     int
				body                                       string
			}{
				{"full", "GET", "", "", "", 200, payload},
				{"head", "HEAD", "", "", "", 200, ""},
				{"validator", "GET", "", "If-None-Match", `"integrity-v1"`, 304, ""},
				{"failed-precondition", "GET", "", "If-Match", `"different"`, 412, ""},
				{"single", "GET", "bytes=1-3", "", "", 206, "123"},
				{"if-range-match", "GET", "bytes=1-3", "If-Range", `"integrity-v1"`, 206, "123"},
				{"if-range-miss", "GET", "bytes=1-3", "If-Range", `"different"`, 200, payload},
				{"unsatisfiable", "GET", "bytes=50-60", "", "", 416, ""},
				{"multiple", "GET", "bytes=1-3,8-9", "", "", 206, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := req.Clone(req.Context())
					r.Method = tc.method
					if tc.rangeValue != "" {
						r.Header.Set("Range", tc.rangeValue)
					}
					if tc.condition != "" {
						r.Header.Set(tc.condition, tc.value)
					}
					before := upstreamCalls
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					h.writes.Wait()
					wantCalls := before
					if tc.condition == "If-Match" || tc.condition == "If-Range" {
						wantCalls++
					}
					if w.Code != tc.status || upstreamCalls != wantCalls {
						t.Fatalf("status %d, origin calls %d", w.Code, upstreamCalls)
					}
					switch tc.name {
					case "multiple":
						media, params, err := mime.ParseMediaType(w.Header().Get("Content-Type"))
						if err != nil || media != "multipart/byteranges" {
							t.Fatalf("multipart content type: %s, %v", media, err)
						}
						m := multipart.NewReader(w.Body, params["boundary"])
						for i, want := range []string{"123", "89"} {
							p, err := m.NextPart()
							if err != nil {
								t.Fatal(err)
							}
							b, err := io.ReadAll(p)
							if err != nil || string(b) != want {
								t.Fatalf("part %d: %q, %v", i, b, err)
							}
						}
						if _, err := m.NextPart(); err != io.EOF {
							t.Fatalf("extra part: %v", err)
						}
					case "unsatisfiable":
						if w.Header().Get("Content-Range") != "bytes */16" {
							t.Fatal(w.Header())
						}
					default:
						if got := w.Body.String(); got != tc.body {
							t.Fatalf("body %q, want %q", got, tc.body)
						}
						if tc.name == "full" && !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
							t.Fatalf("missing sniffed content type: %v", w.Header())
						}
					}
				})
			}
			// A change past the requested range must still prevent a local hit.
			p := integrityFeaturePath(dir, bodyPrefix, servedKey)
			if err := os.WriteFile(p, []byte("0123456789abcde!"), 0600); err != nil {
				t.Fatal(err)
			}
			originUnavailable = true
			before := upstreamCalls
			req.Header.Set("Range", "bytes=0-1")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			h.writes.Wait()
			if w.Code != http.StatusBadGateway || w.Body.Len() != 0 || upstreamCalls != before+1 {
				t.Fatalf("damaged range: status=%d body=%q origin=%d", w.Code, w.Body, upstreamCalls)
			}
		})
	}
}
