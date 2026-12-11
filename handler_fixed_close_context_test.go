package httpcache

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fixedCloseContextStore struct {
	*cache
	entered chan context.Context
	resume  chan struct{}
}

func (c *fixedCloseContextStore) StoreContext(ctx context.Context, res *Resource, keys ...string) error {
	c.entered <- ctx
	<-c.resume
	return c.cache.StoreContext(ctx, res, keys...)
}

func TestFixedClosePublicationContext(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "commit"
		if shutdown {
			name = "shutdown before commit"
		}
		t.Run(name, func(t *testing.T) {
			native, budget, dir := directHandlerCache(t, 4096)
			store := &fixedCloseContextStore{cache: native.(*cache), entered: make(chan context.Context, 1), resume: make(chan struct{})}
			h := NewHandlerWithOptions(store, &fixedCloseOrigin{body: "package"}, &HandlerOptions{
				DirectStage: true, DeferFixedStageClose: true, StagingBudget: budget, TempDir: dir,
			})
			resume := sync.OnceFunc(func() { close(store.resume) })
			t.Cleanup(func() { resume(); h.writes.Wait() })

			type traceKey struct{}
			deadline, stopClient := context.WithTimeout(t.Context(), time.Minute)
			defer stopClient()
			client, cancel := context.WithCancelCause(context.WithValue(deadline, traceKey{}, "fill"))
			defer cancel(nil)
			req := httptest.NewRequestWithContext(client, http.MethodGet, "/object", nil)
			dst := httptest.NewRecorder()
			h.ServeHTTP(dst, req)
			if got := dst.Header().Get(CacheStagingHeader); got != "PENDING" {
				t.Fatalf("staging = %s", got)
			}
			var pub context.Context
			select {
			case pub = <-store.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("store did not reach the publication gate")
			}
			cancel(errors.New("client left after EOF"))
			if _, ok := pub.Deadline(); ok || pub.Err() != nil || context.Cause(pub) != nil || pub.Value(traceKey{}) != "fill" {
				t.Fatal("publication lost the request value or inherited the client lifetime")
			}
			if shutdown {
				expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer stop()
				if err := h.Shutdown(expired); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("shutdown = %v", err)
				}
				select {
				case <-pub.Done():
				default:
					t.Fatal("store context still active after shutdown returned")
				}
				if !errors.Is(context.Cause(pub), context.Canceled) {
					t.Fatalf("publication cancellation cause = %v", context.Cause(pub))
				}
			}
			resume()
			h.writes.Wait()
			if !errors.Is(pub.Err(), context.Canceled) {
				t.Fatal("store context still active after the worker drained")
			}
			checkDirectHandlerEntry(t, native, req, !shutdown, "package")
			budget.assertReleased(t)
		})
	}
}
