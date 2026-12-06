# KTM Operator Runbook

Procedures for diagnosing and recovering from common failure modes of `ktm-agent` in production. Assumes the agent is deployed via the Helm chart in the `ktm-system` namespace.

---

## Quick reference

```
kubectl -n ktm-system get pod -l app.kubernetes.io/name=kube-time-machine
kubectl -n ktm-system logs -l app.kubernetes.io/name=kube-time-machine --tail=100
```

---

## Scenario 1: Agent pod is Running but readyz returns 503

**Symptoms**
- `kubectl -n ktm-system get pod` shows `Running` but `READY 0/1`
- `/readyz` returns HTTP 503 with the plain-text body `not ready`
- `/healthz` returns 200 (liveness unaffected)

**Most likely cause — the agent cannot list Deployments or ConfigMaps**

The typed informers wait for their first list with no timeout. If RBAC denies `list` or `watch` on `deployments.apps` or `configmaps` (ClusterRole or binding missing, edited, or bound to the wrong ServiceAccount), the agent never becomes Ready and never writes a snapshot, but the process keeps running, so the Pod stays `Running` with `READY 0/1`.

_Diagnosis:_
```bash
kubectl -n ktm-system logs deploy/ktm-kube-time-machine | grep -i forbidden
SA=system:serviceaccount:ktm-system:ktm-kube-time-machine
kubectl auth can-i list deployments.apps --as="$SA" -A
kubectl auth can-i list configmaps --as="$SA" -A
```

_Resolution:_ restore the chart's ClusterRole and ClusterRoleBinding, for example with `helm upgrade` to the installed chart version, then wait for `agent: informer caches synced` in the logs.

**Not this cause — invalid `--watch-resources`**

A GVR in `agent.watchResources` that the API server does not serve stops the agent at startup with `check --watch-resources: ...`. One that RBAC denies does not leave the Pod hanging: after 2 minutes the agent exits with `agent: dynamic: informer cache sync timed out after 2m0s` and the Pod restarts. See [Scenario 6](#scenario-6-agent-crash-loop-crashloopbackoff). To remove all extra resources:

```bash
CHART_VERSION=0.1.1-rc.5   # the installed version; `helm list -n ktm-system` shows it
helm upgrade ktm oci://ghcr.io/franklin-osede/charts/kube-time-machine \
  --version "$CHART_VERSION" -n ktm-system --reuse-values \
  --set-json 'agent.watchResources=[]'
```

**Alternative cause — slow initial list**

A slow initial list can delay readiness. If the logs show no `forbidden` errors and the informers still have not synced, check API server latency.

**Alternative cause — the agent lost watch access after it started**

A watch that already runs keeps working after its RBAC is removed, until client-go renews it (every 5 to 10 minutes). From then on every list and watch fails, and the informer keeps serving its last cache. Flushes still succeed, but they write that stale state as if it were the cluster. Once list and watch calls have kept failing for a minute with none succeeding, readiness returns 503 and `ktm_watch_healthy` drops to 0. The logs show `agent: watch failing; recording is stale until it recovers` and client-go's `Failed to watch ... forbidden`.

_Resolution:_ restore RBAC as above. After an outage the agent always relists rather than resuming the old watch. Readiness returns only once the relisted state has reached the in-memory buffer (the logs show `agent: watch recovered; the buffer holds the relisted state`) and a flush taken after that has succeeded, so it can take up to one flush interval. Snapshots written during the outage are stale: a change made in that window appears in the first snapshot after recovery, timestamped then.

**Alternative cause — snapshot writes are failing or stuck**

Readiness requires a successful first flush. It returns 503 after three consecutive flush failures, and also when the last successful flush is older than three intervals, which catches a write that never returns, such as one blocked on a stalled volume. `ktm_last_flush_success_timestamp_seconds` on `/metrics` shows when the last one succeeded. Check the agent logs for `snapshotter: flush failed` and follow [Scenario 2](#scenario-2-agent-stopped-recording--snapshots-freeze).

---

## Scenario 2: Agent stopped recording — snapshots freeze

**Symptoms**
- `ktm snapshot list` shows no new entries after the last known good timestamp
- `kubectl -n ktm-system logs <pod> | grep "flush"` shows no recent flush logs

**Most likely cause — PVC full**

```bash
# The agent is distroless, so run df from a temporary debug container that
# enters the agent container's process namespace. /proc/1/root exposes the
# agent's filesystem, including the PVC mounted at /var/lib/ktm.
POD=$(kubectl -n ktm-system get pod \
  -l app.kubernetes.io/name=kube-time-machine \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n ktm-system debug "$POD" \
  --image=busybox:1.36 \
  --target=agent \
  --profile=general \
  -- sh -c 'df -h /proc/1/root/var/lib/ktm'

# If full, check retention config
helm get values ktm -n ktm-system | grep retainDays

# GC runs before every periodic or burst flush. A restart is only needed if the
# process itself is unhealthy; it does not make GC instantaneous.
```

GC runs on the next flush tick even if the subsequent write fails. After a
restart, the first flush is a full snapshot, written as soon as the informer
caches sync rather than after a full interval. If the PVC is
still full after GC, there may be no history older than the safe anchor to
delete; reduce `retainDays` or expand the PVC through a StorageClass that
supports volume expansion.

**Alternative cause — storage write error**

```bash
kubectl -n ktm-system logs <pod> | grep -E "error|ERR"
# Look for: "storage: write payload", "storage: sync snapshots dir", I/O errors
```

If the node's underlying disk is failing, the only safe option is to move the PVC to a healthy node (or provision a new PVC).

---

## Scenario 3: `ktm snapshot list` shows no history (index corrupt or missing)

**Symptoms**
- The PVC has files under `snapshots/` but `ktm snapshot list` returns empty
- `index.json` is missing or contains invalid JSON

**Self-healing behavior**

`index.json` is a cache rebuilt from `snapshots/*/meta.json` (ADR-0004). Who rebuilds it depends on who opens the store:

- The CLI opens it read-only (`storage.OpenForRead`). It rebuilds the index in memory for that one command and writes nothing, so `ktm` output is correct even while `index.json` on disk stays broken.
- The agent opens it for writing (`storage.NewLocal`) and rewrites `index.json` on disk. Restarting the agent is what repairs the file.

_Manual trigger:_
```bash
# Mount the PVC locally (Mode A) or use a debug pod, then:
rm /var/lib/ktm/index.json
ktm --storage-dir=/var/lib/ktm snapshot list
# Rebuilt in memory only; index.json is rewritten on the next agent start.
```

If `rebuildIndex` produces an empty index but `snapshots/` has directories, check whether `meta.json` is present in each snapshot directory — directories without `meta.json` are skipped.

---

## Scenario 4: `ktm rollback` returns 409 Conflict

**Symptoms**
```
Error: rollback rejected: Deployment/default/api changed in the cluster between preview
and apply. Re-run `ktm rollback` to see the new state and confirm again
```

**Cause and resolution**

This is expected and safe: the resource changed between when you saw the preview and when you confirmed. The optimistic locking (ADR-0006) caught it. Re-run immediately:

```bash
ktm rollback Deployment/default/api --to <snapshot-id>
```

If you're in an automated rollback scenario with frequent conflicts, the resource is under active reconciliation (ArgoCD, Flux, HPA). Coordinate with the controller, then re-run `ktm rollback`; there is no flag that overrides the conflict check.

---

## Scenario 5: `ktm rollback` returns 404 — resource no longer exists

```
Error: Deployment/default/api no longer exists in the cluster. Rollback will
not recreate it, because a deliberate deletion must not be silently undone.
Re-run with --allow-create to recreate it from snapshot
```

Rollback stops rather than recreating. Deleting something is usually deliberate,
and undoing a deletion is a different operation from rolling a resource back —
so recreation is opt-in:

```bash
ktm rollback Deployment/default/api --to <snapshot-id> --allow-create
```

Review the preview carefully: the resource is created without `resourceVersion`,
`uid` or `creationTimestamp` (stripped by `stripServerOwned`), so it is a new
object that merely looks like the old one — anything referencing the previous
UID, such as an ownerReference, will not reattach. If the namespace no longer
exists, create it first.

---

## Scenario 6: Agent crash loop (CrashLoopBackOff)

```bash
kubectl -n ktm-system describe pod <pod>
kubectl -n ktm-system logs <pod> --previous
```

Common causes:

| Log message | Cause | Fix |
|---|---|---|
| `build kube client: ...` | Invalid kubeconfig or in-cluster credentials | Check ServiceAccount binding |
| `open storage: ...` | PVC not mounted / permissions | Check PVC status, fsGroup |
| `parse --watch-resources: agent: malformed GVR ...` | Syntax error in watchResources | Fix values.yaml GVR format |
| `parse --watch-resources: agent: "..." is already recorded by the built-in watches` | `agent.watchResources` lists Deployments or ConfigMaps | Remove the entry; those kinds are always recorded |
| `agent: dynamic: register handler for <resource>: ...` | Programming error (should not happen in released builds) | Check image tag / file a bug |
| `parse --watch-resources: agent: "secrets/v1": Secrets are not recorded ...` | `agent.watchResources` lists Secrets | Remove the entry; Secrets are never recorded |
| `check --watch-resources: agent: discover ...` or `... does not serve ...` | A GVR's group/version or resource is not served, or discovery failed | Install the CRD or fix the GVR; the agent does not start with an unchecked list |
| `check --watch-resources: agent: ... both have Kind "..."` | Two entries, or an entry and a built-in watch, share a Kind | Keep only one of them. If the list changed, use a new PVC ([install.md](install.md#changing-watched-resources)) |
| `agent: dynamic: informer cache sync timed out after 2m0s` | RBAC denies a GVR in `agent.watchResources` | Add a read-only `rbac.extraRules` entry for it, or remove it with `--set-json 'agent.watchResources=[]'` |
| `open storage: storage: another process holds the writer lock` | A second agent is using the same volume | Run one agent per volume; the chart's `Recreate` strategy prevents this during upgrades |
| `storage: unsupported store format` | The volume was written by a newer KTM | Upgrade the agent; see [ADR-0008](adr/0008-store-format-version.md) |

If `describe pod` shows `Last State: Terminated, Reason: OOMKilled`, the
recorded state no longer fits the memory limit; full snapshots need several
times the state in memory. Raise `agent.resources.limits.memory` using
[Sizing memory](install.md#sizing-memory).

---

## Scenario 7: `ktm` fails to reconstruct a snapshot

A `reconstruct: cycle detected in delta chain` error means the predecessor chain loops. A `reconstruct: load <id>` error identifies a snapshot the CLI could not read. Use the ID in the error to locate the affected chain:

```bash
ls /var/lib/ktm/snapshots/
# Find the timestamp range where history stops being readable
ktm --storage-dir=/var/lib/ktm snapshot list | tail -20
```

Deleting an *interior* snapshot directory does not heal the chain — it strands
every delta that follows it, because each delta reconstructs from its `PrevID`
and that link is now dangling. The next full snapshot starts a new chain rather
than bridging the gap, so history before the corruption stays readable and the
deltas between the deleted snapshot and the next full one do not.

Prefer, in order:

1. Reconstruct from the newest full snapshot *after* the corruption — use
   `ktm snapshot list` to find one with `KIND=full`.
2. Do not remove a snapshot directory on its own. The agent rebuilds
   `index.json` only when it is missing or unreadable, so restarting it leaves
   the removed snapshot listed: `snapshot show` and `diff` fail on it, and
   `blame` fails whenever it reaches it. If an unreadable directory must go,
   stop the agent, copy the store, remove the directory and `index.json`
   together, then start the agent so it rebuilds the index from what remains.
   Expect to lose the deltas between the removed snapshot and the next full
   one: they stay listed but cannot be reconstructed.

`ktm` opens storage read-only and never rewrites `index.json`.

---

## Scenario 8: ConfigMap contains sensitive data — restrict namespace

The agent records all ConfigMaps in watched namespaces by design. Secrets are never recorded: `agent.watchResources` refuses them. If a namespace contains ConfigMaps with sensitive values (database passwords, API keys stored in plaintext configs), exclude it:

```bash
CHART_VERSION=0.1.1-rc.5   # the installed version; `helm list -n ktm-system` shows it
helm upgrade ktm oci://ghcr.io/franklin-osede/charts/kube-time-machine \
  --version "$CHART_VERSION" -n ktm-system --reuse-values \
  --set-json 'agent.excludeNamespaces=["kube-system","kube-public","kube-node-lease","sensitive-ns"]'
```

The upgrade restarts the agent with the new list. Snapshots already written still contain the sensitive data until retention expires them past `retainDays`. Do not delete individual snapshot directories to remove it: later snapshots are reconstructed through earlier ones, so deleting one breaks every snapshot that chains through it. To remove the data now, follow [Emergency: delete and rebuild history](#emergency-delete-and-rebuild-history), and delete any copies of the PVC contents.

---

## Recovery checklist after any incident

1. `kubectl -n ktm-system get pod` — pod should be `READY 1/1`
2. Run the `kubectl debug ... df -h /proc/1/root/var/lib/ktm` command from Scenario 2 — PVC should have headroom
3. `ktm snapshot list | tail -5` — verify recent entries exist and timestamps are current
4. `ktm blame Deployment/<ns>/<name>` on a known active resource — verify output renders
5. Check `/metrics`: `ktm_watch_healthy` should be `1`, and `ktm_last_flush_success_timestamp_seconds` should be within the last few intervals. `ktm_flushes_total` rising is not enough on its own: flushes keep succeeding while a watch is broken

---

## Emergency: delete and rebuild history

If the PVC is unrecoverable and you need a clean start:

```bash
# Scale down first to avoid concurrent writes
kubectl -n ktm-system scale deploy/ktm-kube-time-machine --replicas=0

# Delete the PVC (DESTRUCTIVE — all history lost)
kubectl -n ktm-system delete pvc/ktm-kube-time-machine-data

# Re-deploy with the installed chart version (the chart creates a new PVC)
CHART_VERSION=0.1.1-rc.5   # `helm list -n ktm-system` shows it
helm upgrade ktm oci://ghcr.io/franklin-osede/charts/kube-time-machine \
  --version "$CHART_VERSION" -n ktm-system --reuse-values

# The agent will capture a fresh full snapshot on first startup
```
