# Changelog

All notable changes to this project are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.1] - 2026-12-06

First supported release. v0.1.0 was withdrawn (see below); v0.1.1 is the
version to install.

### Added

- `/metrics` exposes `ktm_last_flush_success_timestamp_seconds` and
  `ktm_watch_healthy`.
- Stores carry a `format.json` layout version. The agent and the CLI refuse
  a store written in a newer format before reading or repairing it, so a
  future layout change cannot be misread or corrupted by an older build.
  Stores from v0.1.1-rc.1 have no marker, are read as format 1, and get the
  marker the next time the agent opens them (ADR-0008).
- Publish `ktm` and `ktm-agent` binaries for Linux and macOS (amd64 + arm64)
  and Windows (amd64). Both are required for Mode A: `ktm-agent` records, `ktm`
  queries.
- Publish the multi-architecture agent image and the OCI Helm chart, with
  SHA-256 checksums attached to the release and source/version/revision
  labels on the image.
  Each image index also carries BuildKit's SLSA provenance attestation
  (`mode=max`, unsigned). There is no signature and no SBOM.
- Snapshot retention (`--retain-days`) with garbage collection that keeps the
  most-recent full snapshot before the cutoff as an anchor, so every delta in
  the retention window stays reconstructable.
- Health server exposing `/healthz`, `/readyz`, and `/metrics`, wired to
  Kubernetes liveness and readiness probes and toggleable via
  `agent.health.enabled`.
- Opt-in dynamic resource watches, while keeping the default RBAC minimal.
- `excludeNamespaces` to keep high-churn namespaces out of the history.
- Optimistic-concurrency rollback and declarative-state history commands.
- Formatting, race, vet, build, Helm lint, render, and health-toggle contract
  checks in CI, plus `go mod tidy` drift, `golangci-lint`, and `govulncheck`.
- `ktm rollback` now prints the destination cluster — context, API server, and
  kubeconfig user — before applying anything, including under `--yes`, and
  accepts `--context` to select a kubeconfig context explicitly.
- `storage.retain` (default `true`) annotates the PVC with
  `helm.sh/resource-policy: keep` so `helm uninstall` no longer destroys the
  recorded history, and `storage.existingClaim` binds a fresh install to a PVC
  kept from a previous release.
- An end-to-end test (`test/e2e/e2e.sh`, `make e2e`) that drives the full
  product loop against a real kind cluster: install → record → mutate →
  reconstruct → blame → rollback, plus the create-on-404 refusal and PVC
  retention. Runs in CI on pull requests and pushes to main.
- `values.schema.json`, so invalid chart values fail at `helm install` rather
  than as a CrashLoopBackOff. It also rejects non-read-only verbs in
  `rbac.extraRules`, which would otherwise silently widen a cluster-scoped role.

### Changed

- A successful `ktm rollback` says Kubernetes accepted the update, instead of
  claiming the resource now matches the snapshot: admission webhooks can
  change the object, and a Deployment still has to roll out.
- `ktm rollback` keeps a Deployment's live `spec.replicas` instead of restoring
  the recorded count, which could cut capacity mid-incident, for example
  undoing an HPA scale-up. It prints a note when the counts differ
  (ADR-0006 amendment).
- The chart schema refuses `rbac.extraRules` entries with a wildcard API group
  or resource, or with `secrets`. Such a rule let the agent's service account
  read Secrets, which the agent never records.
- The chart's default memory is now a `256Mi` request and a `512Mi` limit
  (was `64Mi` and `256Mi`). With about 20 MB of ConfigMap data the agent was
  OOMKilled under the old limit while writing full snapshots.
  `docs/install.md` § Sizing memory has the measured runs and their limits.
- The agent sets the Go garbage collector's soft limit to 90% of its
  container's memory limit, which the chart passes in as `KTM_MEMORY_LIMIT`.
  It is a collection target, not a cap. An explicit `GOMEMLIMIT` takes
  precedence.

### Fixed

- Opening a store recovers committed snapshots that `index.json` omits, as a
  crash between writing a snapshot and updating the index leaves. Before,
  such a snapshot was hidden from `list`, `blame` and retention, which could
  delete its base, yet reappeared in any copy whose index was rebuilt. The
  agent persists the repair; the CLI repairs in memory only. A snapshot is
  recovered only if it and every snapshot it is built on load from disk.
- `ktm blame` walks each delta after the snapshot it was built on and judges
  its operation against that snapshot. After a clock step back across an
  agent restart it applied the old run's last delta to the new run's full
  snapshot, and labelled changes by timestamp neighbour, so it could report a
  state no snapshot has, or CREATED and MODIFIED the wrong way round. A full
  snapshot stamped earlier than a snapshot walked before it is marked `?`; a
  step back past the start of the previous run is not detected.
- `ktm blame` reads every delta on the chain, including ones that touch only
  other kinds. It used to walk past an unreadable one and exit cleanly while
  `ktm snapshot show` failed on every snapshot built on it.
- `ktm blame` no longer fails outright when one snapshot cannot be read. It
  prints the rest of the timeline, names the skipped snapshots and exits
  non-zero.
- Readiness now fails when the agent stops receiving changes. Before, an agent
  whose watches were forbidden mid-run (for example, a deleted
  ClusterRoleBinding) stayed Ready and kept writing its stale cache as new
  snapshots, so the history claimed a state the cluster no longer had.
  Readiness now returns 503 once list and watch calls keep failing for a
  minute, including 429 and connection-refused errors that client-go retries
  silently. After such an outage the agent relists instead of resuming the
  watch, and readiness returns only once the relisted state has reached the
  buffer and a flush taken after that has succeeded. The informers sync with
  a plain list instead of WatchList, so that a completed sync is observable.
- Readiness also fails when the last successful flush is older than three
  intervals, so a write stuck on a stalled volume surfaces; before, only
  completed failures counted. `/metrics` no longer waits on a flush in
  progress.
- The install commands in the README and `docs/install.md` stop when a
  download fails, a binary's checksum entry is missing or repeated, or a
  checksum does not match. Before, the binaries were moved into place and made
  executable even after `shasum` reported a mismatch.
- Docs: the runbook no longer describes a CLI hang on a corrupt delta chain
  (`reconstruct` reports the cycle) or a `--force` flag, and no longer says a
  restart repairs the index after a snapshot directory is removed by hand. The
  install guide no longer suggests narrowing the `ClusterRole` to some
  namespaces, which stops the agent from listing.
- Retention could delete the base of a delta inside the retention window.
  GC chose its anchor by timestamp, and a clock step back across an agent
  restart can sort a new full snapshot between a delta and its base. GC now
  never deletes a snapshot that a kept one reaches through `PrevID`, and it
  deletes a snapshot only after everything built on it, so a failed delete
  no longer leaves a delta without its base. The snapshot the agent's next
  delta builds on is always kept.
- Retrying the deletion of a snapshot whose earlier deletion half-failed
  destroyed its tombstone and left an index entry with no data, which made
  `ktm blame` fail for every resource. The retry now completes the deletion.
  Staging a deletion is also fsynced before every index commit that
  completes it, including retries and the repair on startup; a power loss
  could otherwise keep the index change but not the rename, and a later index
  rebuild would bring the snapshot back.
- `ktm rollback` wrote the snapshot's `ownerReferences` and `finalizers`
  back to the cluster. An owner UID from the snapshot may no longer exist,
  and the Kubernetes garbage collector deletes objects whose owners are
  gone; an old finalizer list drops or re-adds protections other
  controllers manage. Update now keeps the live values, and
  `--allow-create` refuses, before the preview, a snapshot that has either.
- `--watch-resources` refuses Deployments and ConfigMaps. Watching them
  dynamically as well as through the built-in watches wrote the same
  resource from two serialisations, producing spurious changes.
- `--watch-resources` refuses Secrets, and refuses at startup two entries,
  or an entry and a built-in watch, with the same Kind. Snapshots key a
  resource by Kind without its API group, so cert-manager and Knative
  `Certificate`s would have overwritten each other. The Kind comes from API
  discovery, and a discovery error stops the agent. History recorded under a
  different list is not checked: change the list only with a new PVC.
- The agent's first full snapshot after every start could miss objects.
  It waited for the informers' caches, which are complete before their
  event handlers have delivered the objects to the buffer, so the snapshot
  was taken from a partial buffer and the next delta "created" the rest.
  On kind with 2,000 ConfigMaps the first full snapshot held 1.6 MiB of a
  66 MiB state. The agent now waits for the handlers. The final flush on
  shutdown had the same gap and is fixed by the same change.
- `docs/install.md` claimed storage scales with change rate, not snapshot
  rate. It does not: full snapshots are written on schedule whether or not
  anything changed. The sizing note now says how to estimate it.
- The chart ignored `agent.excludeNamespaces: []` and kept excluding
  `kube-system`, `kube-public` and `kube-node-lease`. An empty list now
  excludes nothing.
- `ktm rollback` exits non-zero when nothing is written: when the prompt is
  declined, or when there is no terminal and no `--yes`. It exited 0 before.
  **Breaking for scripts that relied on that.**
- Argument errors from `ktm blame` and `ktm rollback` no longer name a
  `--key` flag those commands do not have, rollback refuses an unsupported
  kind before reading storage or contacting the cluster, and the help for
  `blame --namespace` describes what it does: fill in an empty namespace.
- A second agent pointed at a store already in use could rebuild its index
  and clear staged deletions before being refused, because the writer lock
  was taken after the store was opened and repaired. `NewLocal` now takes
  the lock first, so a rejected writer changes nothing.
- `ktm rollback` no longer deletes annotations the recorder does not store.
  Helm and Argo CD ownership and sync annotations, Flux markers and
  `kubectl.kubernetes.io/last-applied-configuration` were removed from the
  live object by the full Update, and the preview did not show it. They now
  keep their live value. Rollback also stopped writing KTM's internal
  `ktm.io/managers` annotation to the cluster, and the preview now renders
  the exact object that is sent.
- `ktm diff` and the `ktm rollback` preview printed each hunk as one long
  line with no `+`/`-` colouring. Every changed line now prints on its own.
- The agent no longer persists an empty full snapshot when the informer caches
  never sync. Previously a CrashLoopBackOff under bad RBAC would append an
  empty reference snapshot on every restart, producing a history whose newest
  full snapshot claimed the cluster was empty.
- Snapshot writes are now durable and recoverable: payload is written before
  metadata so the metadata is the commit point, `fsync` covers both the file
  and its parent directory, and a missing or corrupt `index.json` is rebuilt
  from `snapshots/` instead of preventing startup.
- `:latest` is no longer repointed by prerelease tags.
- Invalid agent flags are rejected at startup instead of panicking.
  `--interval=0` previously reached `time.NewTicker` and panicked, after the
  Kubernetes clients were built, storage was opened, and the writer lock taken.
- `--watch-resources` now requires an explicit version (`resource[.group]/version`).
  The previously documented short forms never worked: the dynamic client performs
  no discovery, so a version-less GVR left the pod Running with
  `WaitForCacheSync` blocked forever.
- Snapshot IDs are validated before being resolved to a path. A manipulated
  `index.json` could previously have directed the retention pass's `RemoveAll`
  outside the snapshots directory.
- `ktm blame`'s `ACTORS` column is now `MANAGERS`. It was never a list of
  actors: `managedFields` names every field manager owning any field on the
  object, which is cumulative and does not identify which one caused the
  transition on that row. The stored data was always correct — the annotation
  has always been `ktm.io/managers` — only the presentation overclaimed. Help
  text now states the limit explicitly. **Breaking for anything parsing
  `ktm blame` output.**
- `ktm` opens the snapshot store read-only. Every CLI command previously opened
  it for writing, and opening for write repairs the store — rebuilding
  `index.json`, and removing tombstones for deletions the agent had staged but
  not yet committed. Since the snapshot directory is already renamed out of
  `snapshots/` at that point, that destroyed the evidence making the deletion
  recoverable. Querying a live store is now safe.
- `ktm rollback` no longer recreates a resource that has been deleted from the
  cluster. A 404 previously fell through to Create, so rolling back could
  silently resurrect a deliberate deletion; recreation is now opt-in behind
  `--allow-create`.
- The health server sets read, read-header, write, and idle timeouts; it
  previously had none while the NetworkPolicy admits kubelet to its port.
- Released binaries are built with a pinned Go 1.26.11 toolchain. The release
  workflow inferred its version from `go.mod`, whose `go 1.26.0` directive names
  an exact patch, so published binaries would have shipped the vulnerable
  standard library.
- Bumped `golang.org/x/net` to v0.62.0 and `golang.org/x/text` to v0.43.0.
  Earlier advisories were reachable from `ktm rollback`; v0.62.0 also clears
  GO-2026-6860 and GO-2026-6866, which a binary scan finds linked in although
  the code never calls them.
- Removed the unused `resources.watch` chart value, which collided with the
  conventional Helm `resources` key and silently did nothing when set.
- The NetworkPolicy now admits kubelet probe traffic, so liveness and readiness
  probes are not blocked by the deny-all ingress rule. Egress stays open
  (`0.0.0.0/0`) with DNS called out explicitly, except the cloud metadata
  service at `169.254.169.254`, which the agent never needs.

### Security

- The published 0.1.1-rc.3, 0.1.1-rc.4 and 0.1.1-rc.5 agent images were
  scanned with Trivy, by hand, after publication; the release workflow does
  not scan. The records, with digests, scanner and DB version, findings and
  their assessment, are in `docs/security/image-scan-v0.1.1-rc.3.md`,
  `docs/security/image-scan-v0.1.1-rc.4.md` and
  `docs/security/image-scan-v0.1.1-rc.5.md`.
- Build with Go 1.26.10 for GO-2026-6809 (`crypto/x509` trusted compromised
  intermediate certificates). `govulncheck` traces it from the health server;
  that server is plain HTTP, but the toolchain moves rather than arguing
  reachability.
- Build with Go 1.26.11 for GO-2026-6859 (`net/http` HTTP/1 server crash via
  a `MaxBytesReader` header race). The agent never calls `MaxBytesReader`;
  the toolchain moves so the shipped binaries scan clean.
- Snapshot directories and files are now created `0700`/`0600` rather than
  `0755`/`0644`.

  **Migration:** existing data is not relabelled. `index.json` picks up the
  tighter mode on its next write, but snapshot `meta.json` and payload files are
  write-once and keep `0644`. To relabel an existing store in place:

  ```bash
  # In-cluster (Mode B), against the agent's PVC mount:
  chmod -R go-rwx /var/lib/ktm
  # Local (Mode A):
  chmod -R go-rwx <your --storage-dir>
  ```
- Documented what the PVC holds: the agent persists full ConfigMap `data`
  cluster-wide as plaintext JSON. Secrets are deliberately not watched and the
  ClusterRole is read-only. See the Security section of `docs/install.md`.

## [0.1.0] - Withdrawn

Initial MVP implementation. The tag and GitHub Release were removed after
publication, leaving unreferenced `0.1.0` packages in GHCR that do not
correspond to any commit in this repository. **Do not install `0.1.0`** — it
predates the correctness and durability fixes listed under 0.1.1.

[Unreleased]: https://github.com/Franklin-Osede/kube-time-machine/compare/v0.1.1...HEAD
[0.1.1]: https://github.com/Franklin-Osede/kube-time-machine/releases/tag/v0.1.1
