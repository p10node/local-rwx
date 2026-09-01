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
- [ ] Gate B — W1 next
- [ ] Gate C — W2 blocked on Gate B
- [ ] Gate D — W3 blocked on Gate B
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
