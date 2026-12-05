package agent

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// Informers wires shared informers for Deployments and ConfigMaps into a
// Buffer. Other kinds are recorded by DynamicInformers.
type Informers struct {
	deployInf cache.SharedIndexInformer
	cmInf     cache.SharedIndexInformer
	buf       *Buffer
	excludeNS map[string]struct{}
	ready     chan struct{}
	// The handlers' own sync state, not the informers': an informer reports
	// synced once its store holds the initial list, before its handlers have
	// delivered those objects to the buffer.
	synced  []cache.InformerSynced
	watches []*watchHealth
}

// NewInformers constructs Informers wired to buf. A resync of 0 disables
// periodic resyncs: the watch already keeps the cache coherent. Events from
// excludeNamespaces never reach the buffer.
func NewInformers(client kubernetes.Interface, buf *Buffer, resync time.Duration, excludeNamespaces []string) *Informers {
	excludeNS := make(map[string]struct{}, len(excludeNamespaces))
	for _, ns := range excludeNamespaces {
		if ns != "" {
			excludeNS[ns] = struct{}{}
		}
	}
	deployHealth, cmHealth := newWatchHealth("deployments"), newWatchHealth("configmaps")
	deployments := client.AppsV1().Deployments(metav1.NamespaceAll)
	configMaps := client.CoreV1().ConfigMaps(metav1.NamespaceAll)
	in := &Informers{
		deployInf: cache.NewSharedIndexInformerWithOptions(
			deployHealth.listerWatcher(
				func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
					return deployments.List(ctx, o)
				},
				deployments.Watch),
			&appsv1.Deployment{}, cache.SharedIndexInformerOptions{ResyncPeriod: resync, ObjectDescription: "deployments"}),
		cmInf: cache.NewSharedIndexInformerWithOptions(
			cmHealth.listerWatcher(
				func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
					return configMaps.List(ctx, o)
				},
				configMaps.Watch),
			&corev1.ConfigMap{}, cache.SharedIndexInformerOptions{ResyncPeriod: resync, ObjectDescription: "configmaps"}),
		watches:   []*watchHealth{deployHealth, cmHealth},
		buf:       buf,
		excludeNS: excludeNS,
		ready:     make(chan struct{}),
	}
	// AddEventHandler fails only on a stopped informer; these are new and not
	// yet started, so an error here is a programming bug.
	deployHealth.store, cmHealth.store = in.deployInf.GetStore(), in.cmInf.GetStore()
	depReg, err := in.deployInf.AddEventHandler(deployHealth.tracking(in.deploymentHandler()))
	if err != nil {
		panic(fmt.Errorf("agent: register Deployment handler: %w", err))
	}
	cmReg, err := in.cmInf.AddEventHandler(cmHealth.tracking(in.configMapHandler()))
	if err != nil {
		panic(fmt.Errorf("agent: register ConfigMap handler: %w", err))
	}
	in.synced = []cache.InformerSynced{depReg.HasSynced, cmReg.HasSynced}
	return in
}

// WithWatchErrorTolerance sets how long list/watch errors may persist before
// WatchStatus reports unhealthy. The default is DefaultWatchErrorTolerance.
func (i *Informers) WithWatchErrorTolerance(d time.Duration) *Informers {
	for _, w := range i.watches {
		w.setTolerance(d)
	}
	return i
}

// WatchStatus reports whether both handlers still deliver the cluster's
// changes to the buffer, and when the latest recovery from an outage reached
// the buffer (zero if none). It turns unhealthy once list/watch calls keep
// failing past the tolerance, and healthy again only after a relist has
// reached the buffer; see watchHealth. A flush that read the buffer before
// the returned time recorded stale state.
func (i *Informers) WatchStatus() (bool, time.Time) {
	return watchStatus(i.watches)
}

// Start runs the informers and blocks until ctx is cancelled, returning
// ctx.Err(). There is no sync timeout: if the initial list never completes,
// Ready never closes and /readyz keeps failing.
func (i *Informers) Start(ctx context.Context) error {
	go i.deployInf.RunWithContext(ctx)
	go i.cmInf.RunWithContext(ctx)
	// WaitForCacheSync returns false only when ctx is done.
	if !cache.WaitForCacheSync(ctx.Done(), i.synced...) {
		return ctx.Err()
	}
	// Closed only once the handlers have delivered the initial list, so
	// nothing waiting on Ready can persist a partial view of the cluster.
	close(i.ready)
	slog.Info("agent: informer caches synced")
	<-ctx.Done()
	return ctx.Err()
}

// Ready returns a channel closed once every object in the initial lists is in
// the buffer. It never closes if ctx is cancelled first.
func (i *Informers) Ready() <-chan struct{} {
	return i.ready
}

// isExcluded reports whether ns is in the exclude list. Excluded namespaces
// are still listed and cached; only their events are dropped.
func (i *Informers) isExcluded(ns string) bool {
	_, ok := i.excludeNS[ns]
	return ok
}

func (i *Informers) deploymentHandler() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			i.handleDeploymentUpsert(obj, "add")
		},
		UpdateFunc: func(_, newObj any) {
			i.handleDeploymentUpsert(newObj, "update")
		},
		DeleteFunc: func(obj any) {
			d, ok := unwrapDelete(obj).(*appsv1.Deployment)
			if !ok {
				slog.Warn("agent: Deployment delete handler got unexpected type",
					"type", fmt.Sprintf("%T", obj))
				return
			}
			if i.isExcluded(d.Namespace) {
				return
			}
			i.buf.Delete(KeyForDeployment(d))
		},
	}
}

func (i *Informers) handleDeploymentUpsert(obj any, op string) {
	d, ok := obj.(*appsv1.Deployment)
	if !ok {
		slog.Warn("agent: Deployment "+op+" handler got unexpected type",
			"type", fmt.Sprintf("%T", obj))
		return
	}
	if i.isExcluded(d.Namespace) {
		return
	}
	key, state, err := MarshalDeployment(d)
	if err != nil {
		slog.Error("agent: marshal Deployment failed",
			"op", op, "namespace", d.Namespace, "name", d.Name, "err", err)
		return
	}
	i.buf.Upsert(key, state)
}

func (i *Informers) configMapHandler() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			i.handleConfigMapUpsert(obj, "add")
		},
		UpdateFunc: func(_, newObj any) {
			i.handleConfigMapUpsert(newObj, "update")
		},
		DeleteFunc: func(obj any) {
			cm, ok := unwrapDelete(obj).(*corev1.ConfigMap)
			if !ok {
				slog.Warn("agent: ConfigMap delete handler got unexpected type",
					"type", fmt.Sprintf("%T", obj))
				return
			}
			if i.isExcluded(cm.Namespace) {
				return
			}
			i.buf.Delete(KeyForConfigMap(cm))
		},
	}
}

func (i *Informers) handleConfigMapUpsert(obj any, op string) {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		slog.Warn("agent: ConfigMap "+op+" handler got unexpected type",
			"type", fmt.Sprintf("%T", obj))
		return
	}
	if i.isExcluded(cm.Namespace) {
		return
	}
	key, state, err := MarshalConfigMap(cm)
	if err != nil {
		slog.Error("agent: marshal ConfigMap failed",
			"op", op, "namespace", cm.Namespace, "name", cm.Name, "err", err)
		return
	}
	i.buf.Upsert(key, state)
}

// unwrapDelete handles DeletedFinalStateUnknown: when the watch missed the
// final state, client-go delivers the last known object wrapped in a
// tombstone. Its key is all a delete needs.
func unwrapDelete(obj any) any {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		return t.Obj
	}
	return obj
}
