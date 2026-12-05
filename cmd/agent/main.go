// Command ktm-agent watches Deployments and ConfigMaps through client-go
// informers and persists periodic snapshots (full + deltas) to a local
// directory, in-cluster on a PersistentVolume or locally against a
// kubeconfig. Flags: ktm-agent -help.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Franklin-Osede/kube-time-machine/internal/agent"
	"github.com/Franklin-Osede/kube-time-machine/internal/health"
	"github.com/Franklin-Osede/kube-time-machine/internal/kubeclient"
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
	"github.com/Franklin-Osede/kube-time-machine/pkg/types"
)

// version is set at release time with -ldflags="-X main.version=...".
var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("ktm-agent: fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		kubeconfig        = flag.String("kubeconfig", "", "path to kubeconfig (empty = try in-cluster, fall back to $KUBECONFIG, then $HOME/.kube/config)")
		storageDir        = flag.String("storage-dir", "/var/lib/ktm", "directory where snapshots are persisted")
		interval          = flag.Duration("interval", 5*time.Minute, "how often to flush snapshots")
		fullEvery         = flag.Int("full-every", 12, "take a full reference snapshot every N flushes")
		healthAddr        = flag.String("health-addr", "127.0.0.1:8080", "HTTP listen address for /healthz, /readyz and /metrics; the Helm chart sets :8080 so kubelet can reach it (empty = disabled)")
		excludeNamespaces = flag.String("exclude-namespaces", "kube-system,kube-public,kube-node-lease", "comma-separated list of namespaces to exclude from watching")
		watchResources    = flag.String("watch-resources",
			"",
			"comma-separated list of resource[.group]/version to watch via dynamic informers (complements typed Deployment/ConfigMap watchers)")
		burstThreshold = flag.Int("burst-threshold", 50,
			"flush early when this many changes accumulate before the next periodic tick; 0 disables burst flushing")
		retainDays  = flag.Int("retain-days", 30, "delete snapshots older than this many days, checked before every flush; 0 keeps all snapshots forever")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if err := validateConfig(*interval, *fullEvery, *burstThreshold, *retainDays); err != nil {
		return err
	}
	memLimit := setMemoryLimit(os.Getenv)

	client, err := kubeclient.NewClient(*kubeconfig)
	if err != nil {
		return fmt.Errorf("build kube client: %w", err)
	}
	dynClient, err := kubeclient.NewDynamicClient(*kubeconfig)
	if err != nil {
		return fmt.Errorf("build dynamic kube client: %w", err)
	}

	// Checked before the store is opened, so a refused list changes nothing
	// on the volume.
	gvrs, err := agent.ParseGVRList(*watchResources)
	if err != nil {
		return fmt.Errorf("parse --watch-resources: %w", err)
	}
	if len(gvrs) > 0 {
		if err := agent.CheckDynamicKinds(client.Discovery(), gvrs); err != nil {
			return fmt.Errorf("check --watch-resources: %w", err)
		}
	}

	// NewLocal takes the writer lock before it repairs anything.
	store, err := storage.NewLocal(*storageDir)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			slog.Error("ktm-agent: close storage", "err", err)
		}
	}()

	excludeNS := splitTrimmed(*excludeNamespaces)

	buf := agent.NewBuffer()
	snap := agent.NewSnapshotter(buf, store, *interval, *fullEvery).
		WithBurstFlush(*burstThreshold, 10*time.Second).
		WithRetention(*retainDays)
	inf := agent.NewInformers(client, buf, 0, excludeNS)
	dynInf := agent.NewDynamicInformers(dynClient, buf, 0, gvrs, excludeNS)
	if len(gvrs) > 0 {
		dynInf = dynInf.WithSyncTimeout(2 * time.Minute)
	}

	// Nothing is persisted before both informer sets have synced: a partial
	// cache must never become a full snapshot.
	allReady := agent.CombinedReady(inf.Ready(), dynInf.Ready())

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	slog.Info("ktm-agent: starting",
		"storageDir", *storageDir,
		"interval", interval.String(),
		"fullEvery", *fullEvery,
		"retainDays", *retainDays,
		"healthAddr", *healthAddr,
		"excludeNamespaces", excludeNS,
		"dynamicResources", *watchResources,
		"goMemoryLimitBytes", memLimit)

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return inf.Start(gctx) })
	g.Go(func() error { return dynInf.Start(gctx) })
	watches := []watchStatus{inf.WatchStatus, dynInf.WatchStatus}
	healthSrv := health.New(*healthAddr, readiness(allReady, watches, snap, maxFlushAge(*interval))).
		WithMetrics(func() string { return agentMetrics(buf, snap, watches) })
	g.Go(func() error { return healthSrv.Run(gctx) })
	g.Go(func() error { return snap.Run(gctx, allReady) })

	runErr := g.Wait()
	finalFlush(allReady, snap)

	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return fmt.Errorf("agent stopped: %w", runErr)
	}
	slog.Info("ktm-agent: stopped cleanly")
	return nil
}

// watchStatus is Informers.WatchStatus or DynamicInformers.WatchStatus.
type watchStatus func() (healthy bool, caughtUpAt time.Time)

// readiness is the /readyz check. Ready means the history is current: the
// caches synced, every handler still delivers changes to the buffer, a flush
// succeeded recently, and, after a watch outage, a flush that read the buffer
// once the relisted state had reached it has succeeded. Synced caches and
// successful flushes alone are not enough: with its watch forbidden, an
// informer keeps serving its last cache, and the agent keeps writing that
// stale state as if it were the cluster.
func readiness(synced <-chan struct{}, watches []watchStatus, snap *agent.Snapshotter, maxAge time.Duration) func() bool {
	return func() bool {
		ok := health.Ready(synced)
		for _, status := range watches {
			healthy, caughtUpAt := status()
			ok = ok && healthy && snap.FlushedSince(caughtUpAt)
		}
		return ok && snap.FlushHealthy(3, maxAge)
	}
}

// maxFlushAge is how old the last successful flush may be before readiness
// fails: three missed intervals, the same allowance as three failed flushes.
func maxFlushAge(interval time.Duration) time.Duration { return 3 * interval }

// flusher is the part of *agent.Snapshotter that finalFlush needs.
type flusher interface {
	Flush(ctx context.Context) (types.SnapshotMeta, error)
}

// finalFlush writes one last snapshot on shutdown, and only once the
// handlers have delivered the initial lists to the buffer: an empty or
// partial buffer must never become a full snapshot. ctx is already cancelled by then, so the flush gets its own
// budget. It reports whether a flush was attempted.
func finalFlush(ready <-chan struct{}, snap flusher) bool {
	select {
	case <-ready:
	default:
		slog.Info("ktm-agent: skipping final flush; informer caches never synced")
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := snap.Flush(ctx); err != nil {
		slog.Error("ktm-agent: final flush failed", "err", err)
	} else {
		slog.Info("ktm-agent: final flush succeeded")
	}
	return true
}

func validateConfig(interval time.Duration, fullEvery, burstThreshold, retainDays int) error {
	// Snapshot IDs have millisecond resolution and a collision fails the
	// flush; a one-second floor keeps periodic flushes well apart.
	if interval < time.Second {
		return fmt.Errorf("--interval must be at least 1s")
	}
	if fullEvery < 1 {
		return fmt.Errorf("--full-every must be at least 1")
	}
	if burstThreshold < 0 {
		return fmt.Errorf("--burst-threshold must be non-negative")
	}
	if retainDays < 0 {
		return fmt.Errorf("--retain-days must be non-negative")
	}
	return nil
}

// agentMetrics renders the /metrics page in Prometheus text format,
// sampled fresh on every request.
func agentMetrics(buf *agent.Buffer, snap *agent.Snapshotter, watches []watchStatus) string {
	var b strings.Builder
	entries := buf.Len()
	pending := buf.PendingChanges()
	flushFull, flushDelta := snap.FlushCounts()

	b.WriteString("# HELP ktm_buffer_entries Current number of entries in the in-memory buffer.\n")
	b.WriteString("# TYPE ktm_buffer_entries gauge\n")
	fmt.Fprintf(&b, "ktm_buffer_entries %d\n\n", entries)

	b.WriteString("# HELP ktm_buffer_pending_changes Change events accumulated since the last flush.\n")
	b.WriteString("# TYPE ktm_buffer_pending_changes gauge\n")
	fmt.Fprintf(&b, "ktm_buffer_pending_changes %d\n\n", pending)

	b.WriteString("# HELP ktm_flushes_total Total number of successful snapshot flushes since startup.\n")
	b.WriteString("# TYPE ktm_flushes_total counter\n")
	fmt.Fprintf(&b, "ktm_flushes_total{kind=\"full\"} %d\n", flushFull)
	fmt.Fprintf(&b, "ktm_flushes_total{kind=\"delta\"} %d\n\n", flushDelta)

	var lastSuccess float64
	if t := snap.FlushHealth().LastSuccess; !t.IsZero() {
		lastSuccess = float64(t.UnixMilli()) / 1000
	}
	b.WriteString("# HELP ktm_last_flush_success_timestamp_seconds Unix time of the last successful scheduled flush; 0 before the first.\n")
	b.WriteString("# TYPE ktm_last_flush_success_timestamp_seconds gauge\n")
	fmt.Fprintf(&b, "ktm_last_flush_success_timestamp_seconds %.3f\n\n", lastSuccess)

	watchOK := 1
	for _, status := range watches {
		if healthy, _ := status(); !healthy {
			watchOK = 0
		}
	}
	b.WriteString("# HELP ktm_watch_healthy 1 while every watch delivers changes; 0 once list/watch errors persist, when new snapshots repeat stale state, until a relist reaches the buffer.\n")
	b.WriteString("# TYPE ktm_watch_healthy gauge\n")
	fmt.Fprintf(&b, "ktm_watch_healthy %d\n", watchOK)

	return b.String()
}

// splitTrimmed splits a comma-separated string, trims each element and
// drops empty ones.
func splitTrimmed(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// memoryLimitEnv carries the container's memory limit in bytes. The chart
// sets it from the downward API, which reports the node's allocatable memory
// when the container has no limit.
const memoryLimitEnv = "KTM_MEMORY_LIMIT"

// setMemoryLimit gives the Go GC a soft limit at 90% of the container's
// memory limit and returns it, or returns 0 and changes nothing when
// GOMEMLIMIT is set or the limit is unknown. It makes the GC work harder as
// runtime memory nears the limit; it does not cap container memory, and the
// runtime exceeds it rather than spend too long in GC.
func setMemoryLimit(getenv func(string) string) int64 {
	if getenv("GOMEMLIMIT") != "" {
		return 0
	}
	n, err := strconv.ParseInt(getenv(memoryLimitEnv), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	limit := n / 10 * 9
	debug.SetMemoryLimit(limit)
	return limit
}
