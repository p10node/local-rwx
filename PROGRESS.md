# Progress

## Decisions
- 2026-09-01 name = local-rwx (provisional lead decision after human-response timeout; confirmation remains open)
- Go module = `github.com/p10node/local-rwx`
- M0 corrected the Pod Security assumption: server namespaces require PSS `privileged`
  enforcement (or exemption), while server containers remain explicitly non-privileged.
- Shared-mode export FSID is generated once and persisted on the backing hostPath; only
  dedicated-mode FSIDs derive from PV UIDs.

## Gates
- [x] Gate 0 environment and bootstrap
  - `docker info >/dev/null && echo ok` → `ok`
  - `kind version` → `kind v0.33.0 go1.27.0 darwin/arm64`
  - `kubectl version --client` → `Client Version: v1.36.1`; `Kustomize Version: v5.8.1`
  - `helm version` → `v4.2.4` (`GoVersion: go1.26.5`, `KubeClientVersion: v1.36`)
  - `go version` → `go1.26.4 darwin/arm64`
- [x] Gate A — W0 merged; 5/5 required checks passed after merge; final W5 APPROVED
- [x] Gate B — W1 controller MVP merged; merged-main static, multi-arch, and kind e2e passed; final W5 APPROVED
- [ ] Gate C — W2 unblocked by Gate B
- [ ] Gate D — W3 unblocked by Gate B
- [ ] Gate E — W4 blocked on Gate D and real hardware

## Open questions for the human
- Confirm final name `local-rwx` (recommended) versus `local-pwx`.
- Is a real Kubernetes cluster with at least three physical nodes available for Gate E? kind is valid only for correctness/smoke tests, not published cross-node benchmark numbers.

## Known issues
- Debian Ganesha 4.3 logs optional D-Bus, Kerberos, and rpcbind failures even though the
  NFSv4.1-only data path works; M1 should suppress these misleading optional-integration logs.
- Dropping all runtime-default Linux capabilities breaks Ganesha VFS `set_threadgroups`;
  the server adds the two required capabilities but currently retains runtime defaults.
- kind performance numbers are development observations only and must not be published as
  real multi-node benchmark results.

## Gate evidence

### Gate 0 — 2026-09-01

```text
ok
kind v0.33.0 go1.27.0 darwin/arm64
Client Version: v1.36.1
Kustomize Version: v5.8.1
version.BuildInfo{Version:"v4.2.4", GitCommit:"3900f434fd3ef2b84065dc04508df48f288dba00", GitTreeState:"clean", GoVersion:"go1.26.5", KubeClientVersion:"v1.36"}
go version go1.26.4 darwin/arm64
```

### Gate A — 2026-09-01

Merged W0 commits through `b0fc491`, then ran the complete harness from merged `main`:

```sh
./hack/spike/run.sh
```

Relevant raw output from `.spike-results/20260901T031508Z/run.log`:

```text
SERVER_IMAGE_SIZE_BYTES=46466206
SERVICE_CLUSTER_IP=10.96.168.214
PV_UID=77496191-51d1-441a-9a29-c9eb805de362
PASS: baseline admission rejects required capabilities and hostPath (plan conflict reproduced)
PERSISTED_SHARED_EXPORT_FSID=50869
PASS: consumers scheduled on different nodes
PASS: consumer A writes and consumer B reads the same RWX PVC
LOCK_SECOND_WAITER_SECONDS=7
PASS: flock is coordinated across nodes and second client blocks until release
PASS: server pod restart preserves mounted clients without consumer restart or ESTALE (local-rwx-server-79c678bbcf-2bjwc -> local-rwx-server-79c678bbcf-lmfcj)
DNS_HOST_GETENT_RC=2 DNS_PROBE_PHASE=Pending
PASS: ClusterIP mounts succeed; Service DNS is not resolvable in the kind node host namespace (getent_rc=2)
PASS: Deployment finalizer blocks unapproved server deletion
PASS: data and persisted shared-export FSID survive Deployment recreation while Service UID and ClusterIP stay unchanged
PASS: Service finalizer holds deletion with the load-bearing UID and ClusterIP unchanged
ALL_CHECKS_PASS
```

Additional parent verification:

```text
linux/amd64 sha256:4febf569100a88801bdf108dbe856d9fc5876184dbf4b171ea8662e540a26c16
linux/arm64 sha256:29ae43bf617ea3f3932f05d512341a863f4ea44165d562f7f093095aeffed05c
MULTIARCH_BUILD_PASS
```

W5 history: first review found the shared/per-PV FSID contradiction plus three harness
coverage/portability defects; all were fixed. The second review found one stale FSID comment;
commit `b0fc491` fixed it. The final closure review returned `APPROVED` with no findings.

### Gate B — 2026-09-01

W1 reviewed branch HEAD `6481f2679a679f1de033cdf07eda960337dd972f` was merged into
local `main` by merge commit `bff3a9c491a5dc884116ac1cd695f9e16f945bb2`.

The definitive fail-closed W5 review covered base `8053c1c2f04a3c0f52e6d884f6e8f54c92d9c534`
through exact W1 HEAD `6481f2679a679f1de033cdf07eda960337dd972f`, tree
`62fc32e10ffc623a0c08d6b5e10213fd6a20e4db`, with base-to-HEAD SHA-256
`e9cb443669bc027a123446a0d6c942593fe74b98fc8f6077e3f8bdbf5ad44ac8`.
Verdict: `APPROVED`; no W1 correctness blocker remained.

Fresh merged-main correctness run:

```sh
LOCAL_RWX_E2E_CLUSTER=local-rwx-gate-b-merged \
  LOCAL_RWX_E2E_RESULTS=.tmp/e2e-gate-b-merged make e2e
```

Relevant raw output from `.tmp/e2e-gate-b-merged/run.log`:

```text
PASS: one generated manifest installs the controller and default StorageClass
PASS: RWX PVC binds and consumers on different workers share data through the Service ClusterIP
PASS: server restart preserves existing mounts with no ESTALE and no consumer restart
PASS: controller restart is idempotent; shared provisioning leaves one PV and does not restart Ganesha
PASS: archiveOnDelete=true preserves the backing data under an archive name
PASS: archiveOnDelete=false removes the backing directory
PASS: Service finalizer blocks deletion while a PV still references its immutable ClusterIP
PASS: ordinary provisioning refuses to replace a missing immutable endpoint
PASS: --recover recreates the deleted Service at the PV-recorded ClusterIP and restores mounts
ALL_E2E_CHECKS_PASS
```

The command exited `0`, deleted all three kind nodes, and `kind get clusters` then returned
`No kind clusters found.` This is correctness evidence only, not a real-hardware benchmark.

Fresh verification on merged `main` at `bff3a9c491a5dc884116ac1cd695f9e16f945bb2`:

```text
make verify                         PASS
go test ./... -count=1              PASS
go vet ./...                        PASS
golangci-lint run ./...             PASS (0 issues)
bash -n test/e2e/run.sh             PASS
sh -n build/server/entrypoint.sh    PASS
git diff --check                    PASS
MERGED_STATIC_PASS
CONTROLLER_MULTIARCH_GATE_B_PASS
SERVER_MULTIARCH_GATE_B_PASS
controller OCI index sha256:722db9af6cd4e8bf669a73bb5d7782438edf0851f00eb6e08116230c12012c87
server OCI index     sha256:957693ab0fa867750beef715827d049776d2e3d6d7318366d8b24dabe2adc486
```

No image, chart, tag, release, or other artifact was published.
