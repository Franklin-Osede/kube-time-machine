package main

import (
	"context"
	"errors"
	"strconv"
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
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
)

// A watch that keeps failing must fail readiness even while flushes keep
// succeeding: those flushes write a stale cache as if it were the cluster.
// Readiness comes back only once a relist succeeds and the change made during
// the outage reaches the buffer.
func TestReadinessFailsWhileWatchIsBrokenAndRecovers(t *testing.T) {
	cmGVR := corev1.SchemeGroupVersion.WithResource("configmaps")
	cmGVK := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "",
		errors.New("ClusterRoleBinding deleted"))

	client := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "before", Namespace: "default"},
	})
	var (
		broken  atomic.Bool
		listRV  atomic.Int64
		mu      sync.Mutex
		watcher *watch.RaceFreeFakeWatcher
	)
	// A real API server returns a newer resourceVersion on every list; the
	// fake tracker returns none, so the reactor supplies one.
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if broken.Load() {
			return true, nil, forbidden
		}
		obj, err := client.Tracker().List(cmGVR, cmGVK, "")
		if err != nil {
			return true, nil, err
		}
		list := obj.(*corev1.ConfigMapList)
		list.ResourceVersion = strconv.FormatInt(listRV.Add(1), 10)
		return true, list, nil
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

	ready := readiness(inf.Ready(), []func() bool{inf.WatchHealthy}, snap, time.Second)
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
	// The relist queues the items before the handler copies them into the
	// buffer, so the two are milliseconds apart rather than ordered.
	waitFor(t, "the change made during the outage reaching the buffer", func() bool {
		_, ok := buf.Snapshot()[agent.KeyForConfigMap(missed)]
		return ok
	})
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
