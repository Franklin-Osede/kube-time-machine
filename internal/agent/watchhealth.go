package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

// DefaultWatchErrorTolerance is how long list/watch calls may keep failing,
// with none succeeding, before the watch counts as broken. It rides out an
// API server restart; a revoked ClusterRoleBinding does not end.
const DefaultWatchErrorTolerance = time.Minute

// watchHealth tracks whether one informer still receives the cluster's
// changes.
//
// An informer whose list/watch fails keeps its last cache and retries, so
// the agent keeps flushing that stale cache as if it were the cluster. The
// tracker sees every list and watch call the informer's reflector makes (see
// listerWatcher). The watch error handler and LastSyncResourceVersion are not
// enough: client-go retries 429 and connection-refused watch errors without
// calling the handler, and a relist of a quiet resource can return the same
// resourceVersion, so recovery would go unnoticed.
type watchHealth struct {
	name string
	now  func() time.Time

	mu           sync.Mutex
	tolerance    time.Duration
	failingSince time.Time // zero while healthy
}

func newWatchHealth(name string) *watchHealth {
	return &watchHealth{name: name, now: time.Now, tolerance: DefaultWatchErrorTolerance}
}

func (w *watchHealth) setTolerance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tolerance = d
}

func (w *watchHealth) failed(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failingSince.IsZero() {
		w.failingSince = w.now()
		slog.Warn("agent: watch failing; recording is stale until it recovers", "resource", w.name, "err", err)
	}
}

// succeeded records a list that returned, which replaces the cache with the
// current state, or a watch that opened, which resumes the stream from the
// cache's resourceVersion with no gap. Either way the cache is current again.
func (w *watchHealth) succeeded() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.failingSince.IsZero() {
		w.failingSince = time.Time{}
		slog.Info("agent: watch recovered", "resource", w.name)
	}
}

// healthy reports false once list/watch calls have kept failing for the
// tolerance with none succeeding.
func (w *watchHealth) healthy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failingSince.IsZero() || w.now().Sub(w.failingSince) < w.tolerance
}

// listerWatcher wraps list and watch so each call's outcome reaches the
// tracker. Errors after ctx is cancelled are shutdown, not failure. A watch
// refused as expired is not a failure either: the reflector relists, and that
// list's outcome counts.
//
// It opts out of WatchList, so the reflector syncs with a plain List: in
// WatchList mode a sync completes only at an in-stream bookmark that no call
// returns, so success could not be observed. This is the list-then-watch path
// client-go used by default before 1.35.
func (w *watchHealth) listerWatcher(
	list func(context.Context, metav1.ListOptions) (runtime.Object, error),
	watchFn func(context.Context, metav1.ListOptions) (watch.Interface, error),
) cache.ListerWatcher {
	return &observedListWatch{ListWatch: &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			obj, err := list(ctx, opts)
			w.observe(ctx, err, false)
			return obj, err
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			wi, err := watchFn(ctx, opts)
			w.observe(ctx, err, k8serrors.IsResourceExpired(err) || k8serrors.IsGone(err))
			return wi, err
		},
	}}
}

func (w *watchHealth) observe(ctx context.Context, err error, ignore bool) {
	switch {
	case ctx.Err() != nil, ignore:
	case err != nil:
		w.failed(err)
	default:
		w.succeeded()
	}
}

type observedListWatch struct{ *cache.ListWatch }

// IsWatchListSemanticsUnSupported makes the reflector use List; see
// watchHealth.listerWatcher.
func (*observedListWatch) IsWatchListSemanticsUnSupported() bool { return true }

// allHealthy reports whether every tracker is healthy.
func allHealthy(ws []*watchHealth) bool {
	for _, w := range ws {
		if !w.healthy() {
			return false
		}
	}
	return true
}
