package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

// DefaultWatchErrorTolerance is how long list/watch calls may keep failing,
// with none succeeding, before the watch counts as broken. It rides out an
// API server restart; a revoked ClusterRoleBinding does not end.
const DefaultWatchErrorTolerance = time.Minute

// watchHealth tracks whether one informer's handler still delivers the
// cluster's changes to the buffer.
//
// An informer whose list/watch fails keeps its last cache and retries, so
// the agent keeps flushing that stale cache as if it were the cluster. The
// tracker sees every list and watch call the informer's reflector makes (see
// listerWatcher). The watch error handler and LastSyncResourceVersion are not
// enough: client-go retries 429 and connection-refused watch errors without
// calling the handler, and a relist of a quiet resource can return the same
// resourceVersion, so recovery would go unnoticed.
//
// A broken watch recovers only through a relist, and only once the handler
// has delivered what that list changed (see listed and delivered). A
// successful call proves the API server answers, not that the buffer holds
// the result: the relist reaches the handler asynchronously.
type watchHealth struct {
	name string
	now  func() time.Time
	// store is the informer's cache, set before the informer runs. A relist
	// is compared against it to find what the handler has yet to deliver.
	store cache.Store

	mu           sync.Mutex
	tolerance    time.Duration
	failingSince time.Time // zero while calls succeed
	catchingUp   bool      // a relist ended an outage; its result is not yet in the buffer
	// listing collects the pages of the relist that ends an outage; nil
	// otherwise.
	listing map[string]string // key → resourceVersion
	// pending is what the handler must still deliver, by key.
	pending map[string]expectation
	// caughtUpAt is when the handler last finished delivering a relist that
	// ended an outage. A flush that read the buffer before then is stale.
	caughtUpAt time.Time
}

// expectation is one delivery a relist owes the handler: the object at the
// listed resourceVersion, or its deletion.
type expectation struct {
	resourceVersion string
	deleted         bool
}

func newWatchHealth(name string) *watchHealth {
	return &watchHealth{name: name, now: time.Now, tolerance: DefaultWatchErrorTolerance}
}

func (w *watchHealth) setTolerance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tolerance = d
}

// brokenLocked reports whether calls have kept failing past the tolerance.
func (w *watchHealth) brokenLocked() bool {
	return !w.failingSince.IsZero() && w.now().Sub(w.failingSince) >= w.tolerance
}

func (w *watchHealth) failed(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failingSince.IsZero() {
		w.failingSince = w.now()
		slog.Warn("agent: watch failing; recording is stale until it recovers", "resource", w.name, "err", err)
	}
}

// listed records one page of a successful list. A list that starts while the
// watch is broken, or while an earlier relist is still being delivered, ends
// the outage: its keys are collected across pages and, on the last page,
// compared with the cache.
func (w *watchHealth) listed(opts metav1.ListOptions, obj runtime.Object) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if opts.Continue == "" {
		w.listing = nil
		if w.brokenLocked() || w.catchingUp {
			// pending survives: a relist during catch-up does not cancel
			// what the previous one still owes the handler.
			w.catchingUp = true
			w.listing = map[string]string{}
		}
	}
	w.failingSince = time.Time{}
	if w.listing == nil {
		return
	}
	items, err := meta.ExtractList(obj)
	if err != nil {
		slog.Warn("agent: cannot read list result; waiting for the next relist", "resource", w.name, "err", err)
		w.listing = nil
		return
	}
	for _, item := range items {
		key, err := cache.MetaNamespaceKeyFunc(item)
		if err != nil {
			continue
		}
		w.listing[key] = resourceVersion(item)
	}
	if lm, err := meta.ListAccessor(obj); err == nil && lm.GetContinue() != "" {
		return // more pages follow
	}

	// The reflector has not replaced its cache yet. Replace notifies the
	// handler of every key the cache lacks or holds at another version, and
	// of each cached key the list lacks. An unchanged object is a sync
	// notification: the agent's handlers, with resync 0, receive it too, but
	// a resyncing handler between resyncs would not, so it is not awaited.
	// The cache leads the handler, which receives notifications later on its
	// own goroutine, so what an earlier relist owes is kept, and a newer
	// expectation for the same key replaces it.
	pending := w.pending
	if pending == nil {
		pending = map[string]expectation{}
	}
	for key, rv := range w.listing {
		if cur, ok := w.cachedVersion(key); !ok || cur != rv {
			pending[key] = expectation{resourceVersion: rv}
		}
	}
	if w.store != nil {
		for _, key := range w.store.ListKeys() {
			if _, ok := w.listing[key]; !ok {
				pending[key] = expectation{deleted: true}
			}
		}
	}
	w.listing = nil
	w.pending = pending
	w.checkCaughtUpLocked()
}

func (w *watchHealth) cachedVersion(key string) (string, bool) {
	if w.store == nil {
		return "", false
	}
	obj, ok, err := w.store.GetByKey(key)
	if err != nil || !ok {
		return "", false
	}
	return resourceVersion(obj), true
}

// delivered records that the handler has passed obj to the buffer.
func (w *watchHealth) delivered(obj any, deleted bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		return
	}
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		return
	}
	want, ok := w.pending[key]
	if !ok {
		return
	}
	if deleted == want.deleted && (deleted || resourceVersion(obj) == want.resourceVersion) {
		delete(w.pending, key)
		w.checkCaughtUpLocked()
	}
}

func (w *watchHealth) checkCaughtUpLocked() {
	if !w.catchingUp || w.pending == nil || len(w.pending) > 0 {
		return
	}
	w.catchingUp, w.pending = false, nil
	w.caughtUpAt = w.now()
	slog.Info("agent: watch recovered; the buffer holds the relisted state", "resource", w.name)
}

// status reports whether the handler still delivers the cluster's changes,
// and when it last caught up after an outage (zero if never).
func (w *watchHealth) status() (bool, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.catchingUp && !w.brokenLocked(), w.caughtUpAt
}

// healthy is status without the catch-up time.
func (w *watchHealth) healthy() bool {
	ok, _ := w.status()
	return ok
}

// tracking wraps h so the tracker learns what reached the buffer. The
// tracker is told after h returns, so delivered means the buffer has it.
func (w *watchHealth) tracking(h cache.ResourceEventHandlerFuncs) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			h.AddFunc(obj)
			w.delivered(obj, false)
		},
		UpdateFunc: func(oldObj, newObj any) {
			h.UpdateFunc(oldObj, newObj)
			w.delivered(newObj, false)
		},
		DeleteFunc: func(obj any) {
			h.DeleteFunc(obj)
			w.delivered(obj, true)
		},
	}
}

// listerWatcher wraps list and watch so each call's outcome reaches the
// tracker. Errors after ctx is cancelled are shutdown, not failure. A watch
// refused as expired is not a failure either: the reflector relists, and that
// list's outcome counts.
//
// Once the watch is broken, a watch that would resume from the old
// resourceVersion is refused as expired, which makes the reflector relist: a
// resumed stream gives no sign of when its backlog has reached the buffer,
// and a list does.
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
			switch {
			case ctx.Err() != nil:
			case err != nil:
				w.failed(err)
			default:
				w.listed(opts, obj)
			}
			return obj, err
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if w.needsRelist() {
				return nil, k8serrors.NewResourceExpired("ktm: relisting after a watch outage")
			}
			wi, err := watchFn(ctx, opts)
			switch {
			case ctx.Err() != nil, k8serrors.IsResourceExpired(err), k8serrors.IsGone(err):
			case err != nil:
				w.failed(err)
			default:
				w.mu.Lock()
				w.failingSince = time.Time{}
				w.mu.Unlock()
			}
			return wi, err
		},
	}}
}

func (w *watchHealth) needsRelist() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.brokenLocked()
}

func resourceVersion(obj any) string {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	m, err := meta.Accessor(obj)
	if err != nil {
		return ""
	}
	return m.GetResourceVersion()
}

type observedListWatch struct{ *cache.ListWatch }

// IsWatchListSemanticsUnSupported makes the reflector use List; see
// watchHealth.listerWatcher.
func (*observedListWatch) IsWatchListSemanticsUnSupported() bool { return true }

// watchStatus combines trackers: healthy only if all are, and the latest
// catch-up time.
func watchStatus(ws []*watchHealth) (bool, time.Time) {
	ok, latest := true, time.Time{}
	for _, w := range ws {
		healthy, at := w.status()
		ok = ok && healthy
		if at.After(latest) {
			latest = at
		}
	}
	return ok, latest
}
