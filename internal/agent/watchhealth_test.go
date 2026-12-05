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
		listObj runtime.Object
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
				if tr.listObj != nil {
					return tr.listObj, nil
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

	t.Run("a watch refused with 429 counts, and recovery goes through a relist", func(t *testing.T) {
		tr := newTracker()
		watchCall(tr, k8serrors.NewTooManyRequests("throttled", 1))
		advance(tr, 2*time.Minute)
		if tr.w.healthy() {
			t.Fatal("persistent 429 on watch left the tracker healthy")
		}
		// Resuming the old stream would hide when its backlog reaches the
		// buffer, so the tracker makes the reflector relist instead.
		tr.watchEr = nil
		if _, err := tr.lw.WatchWithContext(ctx, metav1.ListOptions{}); !k8serrors.IsResourceExpired(err) {
			t.Fatalf("watch after an outage: err = %v, want expired so the reflector relists", err)
		}
		if tr.w.healthy() {
			t.Fatal("healthy before any relist")
		}
		list(tr, nil)
		if !tr.w.healthy() {
			t.Fatal("still unhealthy after a relist with nothing to deliver")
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

// After an outage the tracker stays unhealthy until the handler has passed
// everything the relist changed to the buffer: a successful list is only the
// API server answering, and Replace reaches the handler asynchronously.
func TestWatchRecoveryWaitsForDelivery(t *testing.T) {
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("denied"))
	cm := func(name, rv string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, ResourceVersion: rv}}
	}
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	newTracker := func(pages ...*corev1.ConfigMapList) (*watchHealth, cache.ListerWatcherWithContext, *error) {
		w := newWatchHealth("configmaps")
		w.now = func() time.Time { return now }
		w.setTolerance(time.Minute)
		store := cache.NewStore(cache.MetaNamespaceKeyFunc)
		for _, o := range []*corev1.ConfigMap{cm("changed", "1"), cm("deleted", "1"), cm("same", "1")} {
			_ = store.Add(o)
		}
		w.store = store
		var listErr error
		lw := w.listerWatcher(
			func(_ context.Context, o metav1.ListOptions) (runtime.Object, error) {
				if listErr != nil {
					return nil, listErr
				}
				if o.Continue == "" {
					return pages[0], nil
				}
				return pages[1], nil
			},
			func(context.Context, metav1.ListOptions) (watch.Interface, error) { return watch.NewFake(), nil },
		).(cache.ListerWatcherWithContext)
		return w, lw, &listErr
	}
	breakFor := func(lw cache.ListerWatcherWithContext, listErr *error, d time.Duration) {
		*listErr = forbidden
		_, _ = lw.ListWithContext(context.Background(), metav1.ListOptions{})
		now = now.Add(d)
		*listErr = nil
	}

	t.Run("single page", func(t *testing.T) {
		w, lw, listErr := newTracker(&corev1.ConfigMapList{Items: []corev1.ConfigMap{
			*cm("changed", "2"), *cm("same", "1"), *cm("created", "3"),
		}})
		breakFor(lw, listErr, 2*time.Minute)
		if _, err := lw.ListWithContext(context.Background(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		steps := []struct {
			obj     any
			deleted bool
		}{
			{cm("changed", "1"), false}, // an older event still in the queue
			{cm("changed", "2"), false},
			{cm("created", "3"), false},
			{cache.DeletedFinalStateUnknown{Key: "default/deleted", Obj: cm("deleted", "1")}, true},
		}
		for i, s := range steps {
			if ok, _ := w.status(); ok {
				t.Fatalf("healthy after %d of %d deliveries", i, len(steps)-1)
			}
			w.delivered(s.obj, s.deleted)
		}
		ok, at := w.status()
		if !ok || !at.Equal(now) {
			t.Fatalf("after every delivery: healthy=%v caughtUpAt=%v, want true and %v", ok, at, now)
		}
	})

	t.Run("paginated relist", func(t *testing.T) {
		w, lw, listErr := newTracker(
			&corev1.ConfigMapList{ListMeta: metav1.ListMeta{Continue: "page2"}, Items: []corev1.ConfigMap{*cm("same", "1")}},
			&corev1.ConfigMapList{Items: []corev1.ConfigMap{*cm("changed", "1"), *cm("deleted", "1")}},
		)
		breakFor(lw, listErr, 2*time.Minute)
		if _, err := lw.ListWithContext(context.Background(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		if ok, _ := w.status(); ok {
			t.Fatal("healthy after the first of two pages")
		}
		if _, err := lw.ListWithContext(context.Background(), metav1.ListOptions{Continue: "page2"}); err != nil {
			t.Fatal(err)
		}
		// Every listed object matches the cache: nothing is owed.
		if ok, _ := w.status(); !ok {
			t.Fatal("unhealthy after a relist that changed nothing")
		}
	})

	t.Run("a second relist keeps what the first still owes", func(t *testing.T) {
		w, lw, listErr := newTracker(&corev1.ConfigMapList{Items: []corev1.ConfigMap{
			*cm("changed", "2"), *cm("deleted", "1"), *cm("same", "1"),
		}})
		breakFor(lw, listErr, 2*time.Minute)
		if _, err := lw.ListWithContext(context.Background(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		// The informer applies the relist to its cache before the handler
		// sees it; then the new watch fails and the reflector relists. The
		// second list matches the cache, yet the handler still owes "changed".
		_ = w.store.Update(cm("changed", "2"))
		breakFor(lw, listErr, time.Second)
		if _, err := lw.ListWithContext(context.Background(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		if ok, _ := w.status(); ok {
			t.Fatal("healthy before the handler delivered what the first relist changed")
		}
		w.delivered(cm("changed", "2"), false)
		if ok, _ := w.status(); !ok {
			t.Fatal("unhealthy after the owed delivery")
		}
	})

	t.Run("a short blip needs no catch-up", func(t *testing.T) {
		w, lw, listErr := newTracker(&corev1.ConfigMapList{Items: []corev1.ConfigMap{*cm("changed", "2")}})
		breakFor(lw, listErr, 10*time.Second)
		if _, err := lw.ListWithContext(context.Background(), metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		if ok, at := w.status(); !ok || !at.IsZero() {
			t.Fatalf("healthy=%v caughtUpAt=%v after a blip inside the tolerance", ok, at)
		}
	})
}
