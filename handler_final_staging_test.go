package httpcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The handler owns the single body lease on each request in these tests.
type finalReservationBudget struct {
	*featureBudget
	ordinary, final []int64
	onFinal         func() error
}

type finalReservationLease struct {
	StagingLease
	budget *finalReservationBudget
}

func (b *finalReservationBudget) NewLease(ctx context.Context, kind StageKind) (StagingLease, error) {
	lease, err := b.featureBudget.NewLease(ctx, kind)
	if err != nil || kind != StageHandlerBody {
		return lease, err
	}
	return &finalReservationLease{StagingLease: lease, budget: b}, nil
}

func (l *finalReservationLease) Reserve(n int64) error {
	l.budget.ordinary = append(l.budget.ordinary, n)
	return l.StagingLease.Reserve(n)
}

func (l *finalReservationLease) ReserveFinal(n int64) error {
	l.budget.final = append(l.budget.final, n)
	if l.budget.onFinal != nil {
		if err := l.budget.onFinal(); err != nil {
			return err
		}
	}
	return l.StagingLease.Reserve(n)
}

func TestFinalReservationWire(t *testing.T) {
	const block = 16 << 10
	body := strings.Repeat("12345678", 88<<10) + "tail"
	for _, tc := range []struct {
		name   string
		refuse bool
	}{{"admitted", false}, {"refused", true}} {
		t.Run(tc.name, func(t *testing.T) {
			b := &finalReservationBudget{featureBudget: &featureBudget{limit: int64(len(body)) + 1024}}
			c, dir := directHandlerCacheWithBudget(t, b)
			b.onFinal = func() error {
				b.mu.Lock()
				defer b.mu.Unlock()
				// All grouped bytes are written and the scratch lease has closed.
				if b.used != int64(len(body)-4) || b.active != 1 {
					t.Errorf("before the final reservation: held %d, leases %d", b.used, b.active)
				}
				if tc.refuse {
					return ErrStagingBudgetExceeded
				}
				return nil
			}
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				res := &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(body))}
				OfferFixedLengthResponse(r.Context(), res)
				SelectResponseStage(r.Context(), res)
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Header().Set("Cache-Control", "max-age=3600")
				for offset := 0; offset < len(body); offset += block {
					if _, err := io.WriteString(w, body[offset:min(offset+block, len(body))]); err != nil {
						t.Error(err)
						return
					}
				}
			})
			h := NewHandlerWithOptions(c, upstream, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, StagingBudget: b, TempDir: dir})
			server := httptest.NewServer(h)
			defer server.Close()
			res := dialFixedWire(t, server).get(t, "/file")
			if err := readFixedBody(res, body); err != nil {
				t.Fatal(err)
			}
			h.writes.Wait()
			want := "PENDING"
			if tc.refuse {
				want = "SKIP"
			}
			if trailer := res.Trailer.Get(CacheStagingHeader); trailer != want {
				t.Fatalf("trailer = %q, want %q", trailer, want)
			}
			if !slices.Equal(b.final, []int64{4}) || slices.Contains(b.ordinary, 4) {
				t.Fatalf("final reservation %v, ordinary reservations %v", b.final, b.ordinary)
			}
			if !slices.Contains(b.kinds, StageHandlerBuffer) {
				t.Fatal("buffered stage writes were not exercised")
			}
			checkDirectHandlerEntry(t, c, httptest.NewRequest(http.MethodGet, "/file", nil), !tc.refuse, body)
			b.assertReleased(t)
		})
	}
}

func TestFinalReservationRequiresPreviousSuccess(t *testing.T) {
	for _, reason := range []string{"single write", "earlier refusal", "canceled before last write", "downstream write failed"} {
		t.Run(reason, func(t *testing.T) {
			const body = "previous block and last block"
			limit := int64(4096)
			if reason == "earlier refusal" {
				limit = 1
			}
			b := &finalReservationBudget{featureBudget: &featureBudget{limit: limit}}
			c, dir := directHandlerCacheWithBudget(t, b)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				res := &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(body))}
				OfferFixedLengthResponse(r.Context(), res)
				SelectResponseStage(r.Context(), res)
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Header().Set("Cache-Control", "max-age=3600")
				if reason == "single write" {
					_, _ = io.WriteString(w, body)
					return
				}
				_, _ = io.WriteString(w, body[:2])
				if reason == "canceled before last write" {
					cancel()
				}
				_, _ = io.WriteString(w, body[2:])
			})
			h := NewHandlerWithOptions(c, upstream, &HandlerOptions{DirectStage: true, DeferFixedStageClose: true, StagingBudget: b, TempDir: dir})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/file", nil)
			rec := httptest.NewRecorder()
			var writer http.ResponseWriter = rec
			if reason == "downstream write failed" {
				writer = &failLastBodyWrite{ResponseRecorder: rec}
			}
			h.ServeHTTP(writer, req)
			h.writes.Wait()
			if len(b.final) != 0 || len(b.ordinary) != 1 {
				t.Fatalf("final reservations %v, ordinary %v", b.final, b.ordinary)
			}
			checkDirectHandlerEntry(t, c, req, reason == "single write", body)
			b.assertReleased(t)
		})
	}
}

type failLastBodyWrite struct{ *httptest.ResponseRecorder }

func (w *failLastBodyWrite) Write(b []byte) (int, error) {
	if w.Body.Len() > 0 {
		return 0, errors.New("downstream disconnected")
	}
	return w.ResponseRecorder.Write(b)
}

func TestFinalReservationRefundsShortWrite(t *testing.T) {
	budget := &finalReservationBudget{featureBudget: &featureBudget{limit: 6}}
	c := directCache(t, t.TempDir(), budget)
	s, err := c.NewDirectStage(t.Context(), c.diskRoot, StageHandlerBody, budget)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	capture := &directResponseCapture{stage: s, fixed: true, expected: 6}
	capture.append([]byte("ab"))
	s.writer.w = shortDirectWrite{s.file}
	capture.append([]byte("cdef"))
	if !errors.Is(capture.err, io.ErrShortWrite) || budget.used != 4 || !slices.Equal(budget.final, []int64{4}) {
		t.Fatalf("short final write: err=%v held=%d final=%v", capture.err, budget.used, budget.final)
	}
	if _, err := s.Seal(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("sealing partial body: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	budget.assertReleased(t)
}
