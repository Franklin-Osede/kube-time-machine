package agent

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
)

// With a real informer: after an outage, a relist that succeeds while the
// handler cannot reach the buffer must not make the watch healthy. It turns
// healthy only once the change made during the outage is in the buffer.
func TestWatchStaysUnhealthyUntilTheRelistReachesTheBuffer(t *testing.T) {
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("denied"))
	client := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "before", Namespace: "default", ResourceVersion: "1"},
	})
	var (
		broken    atomic.Bool
		goodLists atomic.Int32
		mu        sync.Mutex
		watcher   *watch.RaceFreeFakeWatcher
	)
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if broken.Load() {
			return true, nil, forbidden
		}
		goodLists.Add(1)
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

	buf := NewBuffer()
	inf := NewInformers(client, buf, 0, nil).WithWatchErrorTolerance(100 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = inf.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	waitUntil(t, "initial sync", func() bool {
		select {
		case <-inf.Ready():
			ok, _ := inf.WatchStatus()
			return ok
		default:
			return false
		}
	})

	broken.Store(true)
	mu.Lock()
	watcher.Stop()
	mu.Unlock()
	missed := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "missed", Namespace: "default", ResourceVersion: "2"}}
	if _, err := client.CoreV1().ConfigMaps("default").Create(ctx, missed, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "unhealthy during the outage", func() bool { ok, _ := inf.WatchStatus(); return !ok })

	// Hold the buffer so the handler blocks on its first write.
	buf.mu.Lock()
	lists := goodLists.Load()
	broken.Store(false)
	waitUntil(t, "a successful relist", func() bool { return goodLists.Load() > lists })
	time.Sleep(200 * time.Millisecond) // time for an early recovery to show
	if ok, _ := inf.WatchStatus(); ok {
		buf.mu.Unlock()
		t.Fatal("healthy after the relist but before the handler delivered it")
	}
	buf.mu.Unlock()

	waitUntil(t, "healthy once delivered", func() bool { ok, _ := inf.WatchStatus(); return ok })
	ok, caughtUpAt := inf.WatchStatus()
	if _, inBuf := buf.Snapshot()[KeyForConfigMap(missed)]; !ok || !inBuf || caughtUpAt.IsZero() {
		t.Fatalf("healthy=%v missed-in-buffer=%v caughtUpAt=%v; want true, true, set", ok, inBuf, caughtUpAt)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}
