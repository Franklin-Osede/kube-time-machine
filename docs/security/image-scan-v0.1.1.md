# Image scan: ktm-agent 0.1.1

Status: **scan complete; the same four Debian findings remain under the
existing owner acceptance for v0.1.1**, for the supported configuration and
review conditions below. Franklin Osede's
[2026-11-09 sign-off](https://github.com/Franklin-Osede/kube-time-machine/pull/24#issuecomment-6738416187)
accepted these four findings for v0.1.1. This scan of the stable image found
no new advisories, changed severity or package versions; the upstream
distroless index is unchanged. This record applies that existing acceptance,
rather than creating a new one. Previous record:
[rc.5](image-scan-v0.1.1-rc.5.md).

## What was scanned

| | |
|---|---|
| Image | `ghcr.io/franklin-osede/ktm-agent:0.1.1`, also `:latest` |
| Index digest | `sha256:7c7c76517dc4dd2adbb664d1dada143ebae03c0cbb44b99a3c577b50f7470275` |
| linux/amd64 manifest | `sha256:1ef53551564304fb8d7ebd4799d1f73e3621e5544bdbfe663e77d14f234abca6` |
| linux/arm64 manifest | `sha256:10eae0dff2b9697494fe00dedabc7e71eed3e40964545eeeca6aca07eddd8a66` |
| Built from | commit `c19c3046dc19e39b6f9a2e153c21cbd2d9f8a562`, release run 47645889252 |
| Base | `gcr.io/distroless/static-debian12:nonroot` (Debian 12.15) |
| Scanner | Trivy 0.73.0, vulnerability DB v2 as of the scan date |
| Scanned | 2026-12-06, both architectures |

Reproduce (results change as the DB is updated; compare against the scan date
above):

```bash
trivy --version
for p in linux/amd64 linux/arm64; do
  trivy image --platform "$p" \
    ghcr.io/franklin-osede/ktm-agent@sha256:7c7c76517dc4dd2adbb664d1dada143ebae03c0cbb44b99a3c577b50f7470275
done
```

The image contains five Debian packages (`base-files`, `ca-certificates`,
`media-types`, `netbase`, `tzdata`) and the `ktm-agent` Go binary.

## Findings

The Go binary has no findings, and `govulncheck -mode=binary` on the
published binaries agrees. Both architectures show the same four Debian LTS
advisories. Trivy reports them as `UNKNOWN` because a DLA carries no CVE and
no severity. The descriptions below come from the advisories themselves.

| Advisory | Package | Installed | Fixed in | What the update does |
|---|---|---|---|---|
| [DLA-4845-1](https://www.debian.org/lts/security/2026/dla-4845-1) (2026-10-20) | `ca-certificates` | `20250419~deb12u1` | `20250419~deb12u2` | Removes the "emSign ECC Root CA - G3" and "Comodo AAA Services root" CAs after compromised eMudhra intermediates (Debian bug 1151413) |
| [DLA-4792-1](https://www.debian.org/lts/security/2026/dla-4792-1) (2026-09-23) | `tzdata` | `2026b-0+deb12u1` | `2026c-0+deb12u1` | tzdata 2026c: Alberta and Morocco rule changes, leap-second list |
| [DLA-4854-1](https://www.debian.org/lts/security/2026/dla-4854-1) (2026-10-23) | `tzdata` | `2026b-0+deb12u1` | `2026e-0+deb12u1` | tzdata 2026e: Northwest Territories and Manitoba rule changes |
| [DLA-4867-1](https://www.debian.org/lts/security/2026/dla-4867-1) (2026-10-29) | `tzdata` | `2026b-0+deb12u1` | `2026f-0+deb12u1` | tzdata 2026f: Cuba rule change |

All four are fixed in Debian. They remain because the upstream distroless
image has not been rebuilt with the fixes: the current
`gcr.io/distroless/static-debian12:nonroot`
(`sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab`,
checked 2026-12-06) shows the same four. Rebuilding KTM today would not remove
them.

## Assessment

**DLA-4845-1, `ca-certificates`.** The stale bundle still trusts two roots
Debian has removed. Go reads that bundle only when a TLS client has no CA of
its own. The agent makes one kind of outbound TLS connection, to the
Kubernetes API server. In the cluster, `rest.InClusterConfig`
(`internal/kubeclient/kubeclient.go`) pins the service account's `ca.crt`,
which the kubelet always mounts, so the system bundle is not consulted. The health server is plain HTTP and makes
no outbound calls. The bundle would be used only if the agent ran outside
the chart with a kubeconfig (`--kubeconfig`, `$KUBECONFIG` or
`~/.kube/config`) that has no certificate-authority data. A kubeconfig exec
credential plugin could also open connections of its own. The chart sets
none of these.

**DLA-4792-1, DLA-4854-1, DLA-4867-1, `tzdata`.** These are timezone rule
updates, not code fixes. Persisted timestamps and the retention cutoff use
UTC (`internal/storage/local.go`, `internal/agent/snapshot.go`), nothing
calls `time.LoadLocation`, and the chart sets no `TZ`. Only log-line
timestamps use local time, so stale rules could only shift those, and only
if an operator set `TZ` to one of the affected zones.

**Decision:** the existing owner acceptance for v0.1.1 applies (see Status). Neither package is on a path the
agent uses in its supported configuration, and no fixed base exists to move
to.

Mitigations in place, as the chart ships by default: distroless base with no
shell or package manager; non-root UID 65532 with a read-only root
filesystem; a ClusterRole limited to `list` and `watch`; a NetworkPolicy
that blocks the cloud metadata endpoint.

## Review when

- a distroless `static-debian12` build ships the fixed versions: rebuild and
  rescan, and the findings should clear;
- any of these advisories gains a CVE or a severity;
- KTM adds an outbound TLS client other than the API server, or uses local
  time for anything other than log lines;
- at every release, which rescans the published image.

## Release gate evidence

Tagged commit: `c19c3046dc19e39b6f9a2e153c21cbd2d9f8a562`, the squash merge of
[PR #38](https://github.com/Franklin-Osede/kube-time-machine/pull/38). Its Git
tree is identical to the PR head `cb53b14`, on which the full local gate
passed with a clean tree (gofmt, vet, `go test -race`, build, tidy,
golangci-lint, govulncheck, helm lint and template, the production-overlay
render, `make e2e` on kind `ktm-e2e` with Kubernetes v1.36.1). CI and E2E
passed on both `cb53b14` and `c19c304`. Local Go: `go1.26.11 darwin/arm64`;
local Helm: `v4.2.3+g43e8b7f`. The
[release workflow](https://github.com/Franklin-Osede/kube-time-machine/actions/runs/47645889252)
passed with Go 1.26.11 and Helm 3.14.0.

| Step | Result |
|---|---|
| Release workflow | PASS: verify, both image architectures, chart, all five binary platforms, GitHub Release |
| GitHub Release | PASS: not a prerelease; the repository's latest release is `v0.1.1` |
| `:latest` | PASS: absent before the tag; after it, `:latest` and `:0.1.1` resolve to the same index digest `sha256:7c7c7651…0275` |
| Image index | PASS: linux/amd64 and linux/arm64; OCI revision label `c19c304` and version label `0.1.1` on both |
| BuildKit provenance | PASS: one `attestation-manifest` per architecture, each referencing its image manifest |
| Published chart | PASS: `version` and `appVersion` are `0.1.1` |
| Release assets | PASS: ten binaries plus `checksums.txt` |
| Downloaded binary checksums | PASS: all ten match `checksums.txt` |
| Downloaded binary toolchain | PASS: `go version` reports Go 1.26.11 for all ten |
| `govulncheck -mode=binary` | PASS: all ten downloaded binaries have no findings |
| Native binary versions | PASS: CLI prints `ktm version 0.1.1`; agent prints `0.1.1` |
| Published image scan | PASS under existing owner acceptance: only the four Debian findings above, identical on both architectures; no Go findings |
| Default chart install | PASS on fresh kind cluster `ktm-stable-default` (arm64): Ready, 10Gi PVC Bound, image `ktm-agent:0.1.1` |
| Production overlay install | PASS on fresh kind cluster `ktm-stable-prod` (arm64) with `-f values-prod.yaml --set storage.storageClassName=standard`: Ready, 50Gi PVC Bound, image `ktm-agent:0.1.1` |
| Running image digest | PASS for both installs: the pod's `imageID` is the published index `sha256:7c7c7651…0275`, and the node's image config `sha256:47bdb208…c24e` is the config of the published linux/arm64 manifest `sha256:10eae0df…8a66` |
| Published-binary quick start | PASS: README install block and quick start run with zsh against the published v0.1.1 macOS arm64 binaries; rollback restores `nginx:1.27` |
| Withdrawn `0.1.0` | PASS: `manifest unknown` |
| Cleanup | PASS: all dedicated test clusters removed |

The amd64 manifest was checked in the registry, scanned and its binaries
verified, but no amd64 node ran it: the test clusters ran on an arm64 host.
The release workflow strips the tag's `v` before stamping binaries, so the
native version output identifies release `v0.1.1`.

Published chart digest:
`sha256:1b924a9643e86d493fdb0b98f368cea20d353487961f8feb93db6f07177cf78c`.
