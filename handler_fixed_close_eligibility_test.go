package httpcache

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestFixedCloseRequiresSelectedOriginLength(t *testing.T) {
	const body = "cold package"
	for _, tc := range []string{"eligible", "no offer", "no selection", "replacement", "normalized unknown", "changed length", "verified body", "vary", "range", "HTTP/2", "short body", "extra after declared end"} {
		t.Run(tc, func(t *testing.T) {
			budget := &finalReservationBudget{featureBudget: &featureBudget{limit: 4096}}
			c, dir := directHandlerCacheWithBudget(t, budget)
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				res := &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(body)), Request: r}
				if tc == "normalized unknown" {
					res.ContentLength = -1
				}
				if tc == "changed length" {
					res.ContentLength += 7
				}
				if tc != "no offer" {
					OfferFixedLengthResponse(r.Context(), res)
				}
				// A transport that has already verified the entire response offers
				// its own file; a fixed-length offer must never override it.
				if tc == "verified body" {
					stage, err := NewResponseStage(r.Context(), dir, StageHandlerBody)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = stage.Close() }()
					if _, err = io.WriteString(stage, body); err != nil {
						t.Error(err)
						return
					}
					sealed, err := stage.Seal()
					if err != nil {
						t.Error(err)
						return
					}
					if !OfferResponseStage(r.Context(), res, sealed) {
						_ = sealed.Close()
						t.Error("sealed offer refused")
						return
					}
				}
				res.ContentLength = int64(len(body))
				if tc == "replacement" {
					copy := *res
					res = &copy
				}
				if tc != "no selection" {
					SelectResponseStage(r.Context(), res)
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Header().Set("Cache-Control", "max-age=3600")
				if tc == "vary" {
					w.Header().Set("Vary", "Accept-Language")
				}
				if tc == "short body" {
					_, _ = io.WriteString(w, body[:3])
					return
				}
				_, _ = io.WriteString(w, body[:3])
				_, _ = io.WriteString(w, body[3:])
				if tc == "extra after declared end" {
					_, _ = io.WriteString(w, "extra")
				}
			})
			h := NewHandlerWithOptions(c, upstream, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, TempDir: dir, StagingBudget: budget})
			req := httptest.NewRequest(http.MethodGet, "/file", nil)
			if tc == "range" {
				req.Header.Set("Range", "bytes=0-1")
			}
			if tc == "HTTP/2" {
				req.ProtoMajor = 2
				req.ProtoMinor = 0
				req.Proto = "HTTP/2.0"
			}
			dst := httptest.NewRecorder()
			h.ServeHTTP(dst, req)
			h.writes.Wait()
			got := dst.Header().Get(CacheStagingHeader)
			if (got == "PENDING") != (tc == "eligible") || tc == "short body" && got != "SKIP" {
				t.Fatalf("unexpected outcome %q", got)
			}
			if tc == "extra after declared end" {
				if got != "SKIP" || dst.Body.String() != body+"extra" {
					t.Fatalf("staging %s, body %q, ordinary reservations %v", got, dst.Body.String(), budget.ordinary)
				}
				checkDirectHandlerEntry(t, c, req, false, "")
			} else if tc == "short body" {
				checkDirectHandlerEntry(t, c, req, false, "")
			} else if dst.Body.String() != body {
				t.Fatalf("body %q", dst.Body.String())
			}
			count := 0
			if tc == "eligible" || tc == "extra after declared end" {
				count = 1
			}
			if len(budget.final) != count || count == 1 && budget.final[0] != int64(len(body)-3) {
				t.Fatalf("unexpected final-write reservation %v", budget.final)
			}
			budget.assertReleased(t)
		})
	}
}
