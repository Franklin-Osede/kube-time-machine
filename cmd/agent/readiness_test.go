package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Franklin-Osede/kube-time-machine/internal/agent"
	"github.com/Franklin-Osede/kube-time-machine/internal/delta"
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
	"github.com/Franklin-Osede/kube-time-machine/pkg/types"
)

// A watch that keeps failing must fail readiness even while flushes keep
// succeeding: those flushes write a stale cache as if it were the cluster.
// Readiness comes back only once a relist succeeds and the change made during
// the outage reaches the buffer.
func TestReadinessFailsWhileWatchIsBrokenAndRecovers(t *testing.T) {
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "",
		errors.New("ClusterRoleBinding deleted"))

	client := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "before", Namespace: "default"},
	})
	var (
		broken  atomic.Bool
		mu      sync.Mutex
		watcher *watch.RaceFreeFakeWatcher
	)
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if broken.Load() {
			return true, nil, forbidden
		}
		return false, nil, nil
	})
	client.PrependWatchReactor("configmaps", func(k8stesting.Action) (bool, watch.Interface, error) {
		if broken.Load() {
			return true, nil, forbidden
		}
		mu.Lock()
		defer mu.Unlock()
		watcher = watch.NewRaceFreeFake()
		return true, watcher, nil
	})

	buf := agent.NewBuffer()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	snap := agent.NewSnapshotter(buf, store, 20*time.Millisecond, 3).WithBurstFlush(0, 0)
	inf := agent.NewInformers(client, buf, 0, nil).WithWatchErrorTolerance(200 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = inf.Start(ctx) }()
	go func() { defer wg.Done(); _ = snap.Run(ctx, inf.Ready()) }()
	t.Cleanup(func() { cancel(); wg.Wait() })

	ready := readiness(inf.Ready(), []watchStatus{inf.WatchStatus}, snap, time.Second)
	waitFor(t, "ready before the outage", ready)

	// Revoke access and end the open watch, as a watch renewal would.
	broken.Store(true)
	mu.Lock()
	watcher.Stop()
	mu.Unlock()
	missed := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "missed", Namespace: "default"}}
	if _, err := client.CoreV1().ConfigMaps("default").Create(ctx, missed, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "not ready once watch errors persist", func() bool { return !ready() })
	_, deltas := snap.FlushCounts()
	waitFor(t, "flushes continuing during the outage", func() bool {
		_, d := snap.FlushCounts()
		return d > deltas+2
	})
	if ready() {
		t.Fatal("ready while the watch is still forbidden")
	}
	if _, ok := buf.Snapshot()[agent.KeyForConfigMap(missed)]; ok {
		t.Fatal("test is invalid: the buffer saw the change while the watch was broken")
	}

	broken.Store(false)
	waitFor(t, "ready again after the relist", ready)
	// Ready means recorded: the change made during the outage is in the
	// buffer and in a snapshot already on disk.
	if _, ok := buf.Snapshot()[agent.KeyForConfigMap(missed)]; !ok {
		t.Fatal("ready before the change made during the outage reached the buffer")
	}
	if _, ok := latestSnapshot(t, store)[agent.KeyForConfigMap(missed)]; !ok {
		t.Fatal("ready before a snapshot recorded the change made during the outage")
	}
}

// Catching up fills the buffer; readiness waits until a flush that read the
// buffer after that has succeeded.
func TestReadinessWaitsForAFlushAfterCatchUp(t *testing.T) {
	buf := agent.NewBuffer()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// No periodic flush in the test's lifetime; a buffered change triggers one.
	snap := agent.NewSnapshotter(buf, store, time.Hour, 3).WithBurstFlush(1, 5*time.Millisecond)
	synced := make(chan struct{})
	close(synced)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = snap.Run(ctx, synced) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "the initial flush", func() bool { return snap.FlushHealthy(3, 0) })

	caughtUpAt := time.Now()
	ready := readiness(synced, []watchStatus{func() (bool, time.Time) { return true, caughtUpAt }}, snap, 0)
	if ready() {
		t.Fatal("ready on a flush that read the buffer before the catch-up")
	}
	buf.Upsert(agent.KeyForConfigMap(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default"}}), []byte(`{}`))
	waitFor(t, "ready after the next flush", ready)
}

// latestSnapshot reconstructs the newest snapshot in store.
func latestSnapshot(t *testing.T, store storage.Store) delta.Snapshot {
	t.Helper()
	ctx := context.Background()
	metas, err := store.List(ctx)
	if err != nil || len(metas) == 0 {
		t.Fatalf("list snapshots: %v (%d)", err, len(metas))
	}
	var chain []storage.Loaded
	for id := metas[len(metas)-1].ID; ; {
		l, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, l)
		if l.Meta.Kind == types.KindFull {
			break
		}
		id = l.Meta.PrevID
	}
	out := chain[len(chain)-1].Full
	for i := len(chain) - 2; i >= 0; i-- {
		out = delta.Apply(out, chain[i].Delta)
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}
