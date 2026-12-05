package agent

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

// The tracker judges health from the outcome of every list and watch call
// the reflector makes, not from client-go's error handler, which misses
// retried watch errors, or from resourceVersion movement, which a quiet
// resource never shows.
func TestWatchHealthFollowsListAndWatchCalls(t *testing.T) {
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("denied"))
	// NewGone is deprecated; the reflector still treats 410 Gone as expired.
	gone := &k8serrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonGone, Code: 410}}

	type tracker struct {
		w       *watchHealth
		clock   *time.Time
		listErr error
		watchEr error
		lw      cache.ListerWatcherWithContext
	}
	newTracker := func() *tracker {
		tr := &tracker{clock: new(time.Time)}
		*tr.clock = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		tr.w = newWatchHealth("configmaps")
		tr.w.now = func() time.Time { return *tr.clock }
		tr.lw = tr.w.listerWatcher(
			func(context.Context, metav1.ListOptions) (runtime.Object, error) {
				if tr.listErr != nil {
					return nil, tr.listErr
				}
				return &corev1.ConfigMapList{}, nil
			},
			func(context.Context, metav1.ListOptions) (watch.Interface, error) {
				if tr.watchEr != nil {
					return nil, tr.watchEr
				}
				return watch.NewFake(), nil
			}).(cache.ListerWatcherWithContext)
		return tr
	}
	ctx := context.Background()
	list := func(tr *tracker, err error) {
		tr.listErr = err
		_, _ = tr.lw.ListWithContext(ctx, metav1.ListOptions{})
	}
	watchCall := func(tr *tracker, err error) {
		tr.watchEr = err
		_, _ = tr.lw.WatchWithContext(ctx, metav1.ListOptions{})
	}
	advance := func(tr *tracker, d time.Duration) { *tr.clock = tr.clock.Add(d) }

	t.Run("failures past the tolerance fail, one successful list recovers", func(t *testing.T) {
		tr := newTracker()
		list(tr, forbidden)
		advance(tr, 59*time.Second)
		if !tr.w.healthy() {
			t.Fatal("unhealthy inside the tolerance")
		}
		list(tr, forbidden)
		advance(tr, 2*time.Second)
		if tr.w.healthy() {
			t.Fatal("healthy after failures persisted past the tolerance")
		}
		// A quiet resource returns the same resourceVersion; the call's
		// success alone must recover.
		list(tr, nil)
		if !tr.w.healthy() {
			t.Fatal("still unhealthy after a successful list")
		}
	})

	t.Run("a watch refused with 429 counts, though client-go retries it silently", func(t *testing.T) {
		tr := newTracker()
		watchCall(tr, k8serrors.NewTooManyRequests("throttled", 1))
		advance(tr, 2*time.Minute)
		if tr.w.healthy() {
			t.Fatal("persistent 429 on watch left the tracker healthy")
		}
		watchCall(tr, nil)
		if !tr.w.healthy() {
			t.Fatal("a watch that opened did not recover")
		}
	})

	t.Run("a list cut short with EOF counts", func(t *testing.T) {
		tr := newTracker()
		list(tr, io.ErrUnexpectedEOF)
		advance(tr, 2*time.Minute)
		if tr.w.healthy() {
			t.Fatal("lists failing with EOF were treated as benign")
		}
	})

	t.Run("an expired watch is not a failure; the relist decides", func(t *testing.T) {
		tr := newTracker()
		watchCall(tr, k8serrors.NewResourceExpired("too old"))
		watchCall(tr, gone)
		advance(tr, 2*time.Minute)
		if !tr.w.healthy() {
			t.Fatal("an expired watch marked the tracker unhealthy")
		}
	})

	t.Run("errors after shutdown do not count", func(t *testing.T) {
		tr := newTracker()
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		tr.listErr = context.Canceled
		_, _ = tr.lw.ListWithContext(cancelled, metav1.ListOptions{})
		advance(tr, 2*time.Minute)
		if !tr.w.healthy() {
			t.Fatal("shutdown counted as a failure")
		}
	})

	t.Run("a success between failures starts a new streak", func(t *testing.T) {
		tr := newTracker()
		list(tr, forbidden)
		advance(tr, 50*time.Second)
		list(tr, nil)
		list(tr, forbidden)
		advance(tr, 30*time.Second)
		if !tr.w.healthy() {
			t.Fatal("the new streak inherited the old start time")
		}
	})
}
