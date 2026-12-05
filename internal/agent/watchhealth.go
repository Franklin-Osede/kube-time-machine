package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/cache"
)

// DefaultWatchErrorTolerance is how long list/watch errors may persist,
// with no successful sync in between, before the watch counts as broken. It
// rides out an API server restart; a revoked ClusterRoleBinding does not end.
const DefaultWatchErrorTolerance = time.Minute

// watchHealth tracks whether one informer still receives the cluster's
// changes.
//
// An informer whose list/watch fails keeps its last cache and retries with
// backoff, so the agent keeps flushing that stale cache as if it were the
// cluster. client-go reports each failure to the watch error handler but has
// no success callback, so recovery is read from LastSyncResourceVersion: the
// reflector moves it only after a successful list or watch event. On a live
// cluster a relist always returns a newer resourceVersion (node leases alone
// renew every few seconds), so an unchanged value means nothing has synced.
// If it ever stays equal the failure is in the safe direction: not ready.
type watchHealth struct {
	name       string
	lastSyncRV func() string
	now        func() time.Time

	mu           sync.Mutex
	tolerance    time.Duration
	failingSince time.Time // zero while healthy
	rvAtError    string
}

func newWatchHealth(name string, lastSyncRV func() string) *watchHealth {
	return &watchHealth{name: name, lastSyncRV: lastSyncRV, now: time.Now, tolerance: DefaultWatchErrorTolerance}
}

// register installs the tracker as inf's watch error handler. It must run
// before the informer starts.
func (w *watchHealth) register(inf cache.SharedIndexInformer) error {
	return inf.SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
		cache.DefaultWatchErrorHandler(ctx, r, err) // keeps client-go's logging
		w.observe(err)
	})
}

func (w *watchHealth) setTolerance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tolerance = d
}

func (w *watchHealth) observe(err error) {
	if benignWatchError(err) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failingSince.IsZero() {
		w.failingSince = w.now()
		slog.Warn("agent: watch failing; recording is stale until it recovers", "resource", w.name, "err", err)
	}
	w.rvAtError = w.lastSyncRV()
}

// healthy reports false once errors have persisted for the tolerance with no
// successful sync since the last one.
func (w *watchHealth) healthy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failingSince.IsZero() {
		return true
	}
	if w.lastSyncRV() != w.rvAtError {
		w.failingSince = time.Time{}
		slog.Info("agent: watch recovered", "resource", w.name)
		return true
	}
	return w.now().Sub(w.failingSince) < w.tolerance
}

// benignWatchError reports errors that end a watch in normal operation. The
// reflector relists after them; if that relist fails, the failure is
// reported separately and counts.
func benignWatchError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		k8serrors.IsResourceExpired(err) || k8serrors.IsGone(err)
}

// allHealthy reports whether every tracker is healthy. Each one is checked,
// so recovery is noticed on all of them in the same call.
func allHealthy(ws []*watchHealth) bool {
	ok := true
	for _, w := range ws {
		if !w.healthy() {
			ok = false
		}
	}
	return ok
}
