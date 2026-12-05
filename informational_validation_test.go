package httpcache

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEarlyHintsPreserveClientPreconditionsDuringValidation(t *testing.T) {
	const oldTag, newTag = `"old"`, `"new"`
	for _, tc := range []struct {
		name         string
		originStatus int
		wantStatus   int
		wantBody     string
		wantCached   string
	}{
		{"unchanged", http.StatusNotModified, http.StatusOK, "old body", "old body"},
		{"replaced", http.StatusOK, http.StatusNotModified, "", "new body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			origin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					w.Header().Set("Cache-Control", "public, max-age=0")
					w.Header().Set("ETag", oldTag)
					_, _ = io.WriteString(w, "old body")
				case 2:
					if tag := r.Header.Get("If-None-Match"); tag != oldTag {
						t.Errorf("origin validator = %q, want %q", tag, oldTag)
					}
					w.Header().Set("Link", "</during-validation>")
					w.WriteHeader(http.StatusEarlyHints)
					w.Header().Del("Link")
					w.Header().Set("Cache-Control", "public, max-age=3600")
					if tc.originStatus == http.StatusNotModified {
						w.Header().Set("ETag", oldTag)
						w.WriteHeader(tc.originStatus)
						return
					}
					w.Header().Set("ETag", newTag)
					_, _ = io.WriteString(w, "new body")
				default:
					http.Error(w, "unexpected origin request", http.StatusBadGateway)
				}
			})
			h := NewSharedHandler(newServeFlowCache(t), origin)
			done := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(w, r)
				done <- struct{}{}
			}))
			t.Cleanup(func() {
				server.Close()
				h.writes.Wait()
			})
			client := server.Client()
			client.Timeout = 5 * time.Second
			request := func(conditional bool, wantStatus int, wantBody string) {
				t.Helper()
				var hints int
				trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, hdr textproto.MIMEHeader) error {
					hints++
					if code != http.StatusEarlyHints || hdr.Get("Link") != "</during-validation>" {
						t.Errorf("unexpected hint: %d %v", code, hdr)
					}
					return nil
				}}
				req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				if conditional {
					req.Header.Set("If-None-Match", newTag)
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				body, err := io.ReadAll(res.Body)
				if err != nil || res.StatusCode != wantStatus || string(body) != wantBody || res.Header.Get("Link") != "" {
					t.Fatalf("response %d %q, headers %v, error %v", res.StatusCode, body, res.Header, err)
				}
				if conditional && hints != 1 || !conditional && hints != 0 {
					t.Fatalf("received %d hints, conditional request = %t", hints, conditional)
				}
				featureAwait(t, done)
				h.writes.Wait()
			}
			request(false, http.StatusOK, "old body")
			request(true, tc.wantStatus, tc.wantBody)
			request(false, http.StatusOK, tc.wantCached)
			if n := calls.Load(); n != 2 {
				t.Fatalf("origin requests = %d, want 2", n)
			}
		})
	}
}

func TestValidationDoesNotForwardHintsAfterCancellation(t *testing.T) {
	started, release, sent := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	origin := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.Header().Set("Link", "</late>")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.WriteHeader(http.StatusNotModified)
		close(sent)
	})
	h := NewSharedHandler(newServeFlowCache(t), origin)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := newCacheRequest(httptest.NewRequestWithContext(ctx, http.MethodGet, "http://origin/file", nil))
	if err != nil {
		t.Fatal(err)
	}
	res := NewResourceBytes(http.StatusOK, []byte("old"), http.Header{"Etag": {`"old"`}})
	w := httptest.NewRecorder()
	w.Code = 0
	returned := make(chan struct{})
	go func() {
		h.validateUpstreamResponse(w, req, res)
		close(returned)
	}()
	featureAwait(t, started)
	cancel()
	featureAwait(t, returned)
	unblock()
	featureAwait(t, sent)
	if w.Code != 0 || w.Header().Get("Link") != "" {
		t.Fatalf("canceled validation wrote to client: %d %v", w.Code, w.Header())
	}
}

func TestValidationSwitchingProtocolsIsTerminal(t *testing.T) {
	record := &validationResponse{header: make(http.Header)}
	record.WriteHeader(http.StatusSwitchingProtocols)
	record.Flush()
	if record.status != http.StatusSwitchingProtocols {
		t.Fatalf("validation recorder committed %d after 101", record.status)
	}
	exchange := newValidationExchange()
	defer func() { _ = exchange.reader.Close() }()
	exchange.serve(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
	}), httptest.NewRequest(http.MethodGet, "/", nil))
	if exchange.status != http.StatusSwitchingProtocols {
		t.Fatalf("validation exchange committed %d after 101", exchange.status)
	}
}
