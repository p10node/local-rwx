# Progress

## Decisions
- 2026-09-01 name = local-rwx (provisional lead decision after human-response timeout)
- **2026-09-03 name confirmed by the owner: `local-rwx`.** It was already the name in code, so
  nothing changes: module path `github.com/p10node/local-rwx`, images
  `ghcr.io/p10node/local-rwx-{controller,server}`, StorageClasses `local-rwx` and
  `local-rwx-hostpath`, API group `local-rwx.p10node.io`. `local-pwx` is dropped.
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
  - `go version` → `go1.27.1 darwin/arm64`
- [x] Gate A — W0 merged; 5/5 required checks passed after merge; final W5 APPROVED
- [x] Gate B — W1 controller MVP merged; merged-main static, multi-arch, and kind e2e passed; final W5 APPROVED
- [x] Gate C — re-run 2026-09-03 on the post-rescan candidate; all four packaging scenarios
  passed, including the pinned v0.1.0 to v0.3.0 upgrade
- [ ] Gate D — descoped 2026-09-02: dedicated mode left the supported v0.3.0 surface, so the
  isolation suite is opt-in and non-gating; the remaining non-isolation checks move into Gate C
- [x] Gate E — answered 2026-09-03: no benchmark is published, because the hardware offered is
  three VMs on one physical host. Gate E gates the claim, not the release; `make gate-e` passes
  on the committed `NO_PUBLISHED_BENCHMARK` declaration

## Open questions for the human
- ~~Confirm final name `local-rwx` versus `local-pwx`.~~ Answered 2026-09-03: `local-rwx`.
  Nothing in the tree changes; the name was never `local-pwx` anywhere but the mockup.
- ~~Is a real Kubernetes cluster with at least three physical nodes available for Gate E?~~
  Answered 2026-09-03: the hosts offered are three virtual machines on **one** physical host,
  so no benchmark is published and `docs/benchmarks.md` records that reason. Ask again only if
  three distinct machines appear; the release no longer waits on it.

## Known issues
- The server entrypoint suppresses Debian Ganesha 4.3 optional D-Bus, Kerberos, and rpcbind
  integrations; the lifecycle e2e suite verifies quiet NFSv4-only startup and no listener on
  port 111.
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

### Gate C — 2026-09-02 — HISTORICAL EVIDENCE, SUPERSEDED

The fail-fast serial run used its then-current candidate for manifest, Helm, Kustomize, and
the pinned historical v0.1.0-to-v0.3.0 upgrade:

```sh
for scenario in manifest helm kustomize upgrade; do
  LOCAL_RWX_ACCEPTANCE_CLUSTER="local-rwx-gate-c-final-$scenario" \
    ./test/packaging/acceptance.sh "$scenario"
done
```

Raw log: `.tmp/gate-c-final.log`. Final marker:

```text
GATE_C_PASS 2026-09-01T23:05:31Z
```

The upgrade retained the Helm release at revision 2, immutable Service/PV endpoint identity,
shared export FSID, consumer UID and restart count zero; pre-upgrade data remained readable,
post-upgrade writes succeeded, and no `ESTALE` appeared. Every cluster was deleted. Source
changes after this run make it historical evidence only, not a current Gate C PASS.

### Gate D — 2026-09-02 — BLOCKED

Two fresh runs on Kubernetes 1.35 with Calico v3.31.6 demonstrated topology-dependent behavior:

```sh
bash -o pipefail -c './test/e2e/run.sh 2>&1 | tee .tmp/gate-d-current.log'
bash -o pipefail -c './test/e2e/run.sh 2>&1 | tee .tmp/gate-d-adversarial.log'
```

The first command exited `0` with `ALL_E2E_CHECKS_PASS`. It proved shared RWX, hostpath WFFC
and node affinity, one placement of dedicated consumer/outsider pods, database warning,
dedicated cleanup, capability bounds, server/controller restart, archive/delete behavior,
immutable ClusterIP recovery, quiet NFSv4-only startup, shared-server GC, and retain/rebind
migration. It is not accepted as final isolation evidence because its dedicated probe used one
unconstrained outsider placement.

The adversarial run started an outsider before dedicated endpoint publication and added raw
TCP probes from the mounted consumer and normal pods pinned to every cluster node, against both
the server PodIP and Service ClusterIP. It exited `1` and deleted all three kind nodes because
the authorized `dedicated-consumer` itself did not become Ready within 180 seconds. This fresh
failure occurred after moving NetworkPolicy creation before Deployment creation and after adding
node InternalIP and Node pod-CIDR peers. Earlier live evidence also showed the opposite unsafe
failure mode: an outsider could reach the Service ClusterIP continuously for more than 60 seconds.

Together the runs show that standard NetworkPolicy around an in-tree NFS ClusterIP cannot
portably distinguish an authorized kernel mount from arbitrary pod TCP: NAT/policy ordering and
observed source identity vary with placement and dataplane. A one-off green topology is not a
release guarantee. Gate D and release remain red pending an authenticated per-volume path or an
explicitly CNI-specific pre-DNAT security backend with its own conformance matrix. No image,
chart, tag, commit, or release was published.

### Final non-cluster verification — 2026-09-02

After the final NetworkPolicy ordering, adversarial harness, and documentation changes, the
following checks passed on the blocked candidate: deterministic `make generate` twice, `make
test`, uncached `go test ./...`, `go vet ./...`, `golangci-lint run ./...`, `make build`, packaging
tests, `helm lint`, shell syntax checks, and `git diff --check`. Marker:

```text
FINAL_NON_CLUSTER_GATES_PASS
GENERATION_FINGERPRINT=3ebac0580f5a745001dd50e07a5609106664941da7baead4cc302c32e0f5e8b3
```

These green static gates do not override mandatory Gate D or owner-blocked Gate E.

### Independent W5 — 2026-09-02 — BLOCKED

The final read-only review independently recomputed candidate fingerprint
`c9ed6bac54429eb18cf0ab5fd1350f5312a87b5321ff0379441c06feb7007d5f` at both the start and end
of review. Its verdict was `BLOCKED`. It confirmed stale Gate C evidence, mandatory Gate D
failure, the portable NetworkPolicy limitation, and owner-blocked Gate E. It also identified
four additional release blockers that were not remediated because the candidate already has no
truthful release path:

1. The node agent mounts the complete host root read-only and its shared ServiceAccount can patch
   any Node object. Kubernetes RBAC cannot restrict that permission to the pod's own node or to
   the three telemetry annotations. A least-privilege telemetry transport is required; merely
   removing the unused `update` verb does not close the `patch` privilege.
2. Image-upgrade preflight validates a Service ClusterIP against itself rather than reconciling it
   with the immutable address recorded by managed PVs. A forcibly recreated Service could pass
   preflight while existing PVs still reference its old address.
3. The v0.1.0 fixture test pins self-declared hashes rather than deriving exact provenance from
   historical commit `2a65cb42ece588705390949214af0385d6fdc128`; the observed files differ from
   the commit by trailing-newline bytes even though their current semantics match.
4. The tag release workflow has no fail-closed Gate E owner-evidence guard. If C and D later turn
   green, a tag could publish without authorized physical-hardware evidence.

No W5 approval was issued. The post-review documentation correction changes the candidate bytes,
so the reviewed fingerprint is retained only as evidence of the blocked snapshot, not approval of
the current worktree. No commit, tag, image, chart, or release was published.

### Descope decision — 2026-09-02 — dedicated mode

Owner decision after the `BLOCKED` W5 review: `mode: dedicated` leaves the supported v0.3.0
surface rather than shipping an isolation claim the architecture cannot keep. Gate D is no longer
a release gate.

The mode is not deleted; it is fenced:

- The controller refuses to provision `mode: dedicated` unless started with `--enable-dedicated`
  (Helm `controller.enableDedicated`, default `false`), and emits an actionable `ModeNotEnabled`
  Warning Event naming both the shared alternative and the opt-in flag.
- Deletion and endpoint cleanup stay available with the flag off, so turning the mode off never
  strands a volume that was provisioned while it was on. `TestDeleteDedicatedVolumeSucceedsWhenModeIsDisabled`
  locks that in.
- The default `deploy/manifest/local-rwx.yaml` renders unchanged: the chart emits no flag when the
  value is `false`, and packaging equivalence still passes.
- `test/e2e/run.sh` asserts the descope by default — a dedicated PVC must stay unbound, emit
  `ModeNotEnabled`, and create no `local-rwx-ded-*` server. `LOCAL_RWX_E2E_DEDICATED=1` runs the
  experimental isolation suite instead, and its result no longer fails the run.
- `README.md`, `docs/modes.md`, and `docs/security.md` state that dedicated mode is experimental,
  off by default, not covered by release acceptance, and not a security boundary.

What this does not change: portable per-volume authorization still needs an authenticated path or
an explicitly CNI-specific pre-DNAT backend with its own conformance matrix. Neither exists, and
neither is promised in v0.3.0.

Still open after this decision:

- Gate C must be re-run on the final candidate; its recorded evidence is stale.
- Gate E still requires authorized physical hardware and is owner-only.

No commit beyond the local branch, and no tag, image, chart, or release was published.

### W5 findings remediated — 2026-09-02

All four additional W5 blockers are fixed, each with a regression lock:

1. **Agent privilege.** The agent held cluster-wide `nodes: get, update, patch` and mounted host
   `/` read-only. RBAC cannot scope a Node write to the writer's own Node, so any compromised
   agent pod could taint, label, or cordon every Node; host `/` also exposed `/var/lib/kubelet`,
   which holds every Secret mounted on that node. Free-space telemetry now travels on a Lease
   named after the node in `local-rwx-server`; the agent ClusterRole drops to
   `nodes: get, list, watch` with lease writes from a namespaced Role. Host mounts are now only
   read-only `/usr`, `/sbin`, `/bin`, `/proc`, and the storage path. Locked by
   `TestSelectIgnoresFreeSpaceAnnotationsOnTheNodeObject`, `failOnNodeWrites` in the agent tests,
   `TestAgentHoldsNoClusterScopedWriteOrHostRoot` against the shipped manifest, and an e2e
   assertion that the Node object stays clean.
2. **Upgrade preflight.** `validateService` was called with the Service's own ClusterIP, making
   the check a tautology; a recreated Service with a fresh address passed preflight while its PVs
   still mounted the old one. `provisioner.RecordedEndpointIPs` now supplies the immutable address
   managed PVs actually mount, and a disagreement fails the whole fleet's preflight before any
   mutation, naming both addresses and pointing at `--recover`. Inconsistent PV bookkeeping also
   fails closed rather than picking a winner.
3. **Fixture provenance.** The v0.1.0 chart fixture pinned sha256 hashes about itself, and its six
   files were not the historical bytes — each had its trailing newline stripped. The fixture is
   restored to the exact bytes of `2a65cb42ece588705390949214af0385d6fdc128`, and the test now
   recomputes each file's git blob id and requires the tree at that commit to reference exactly
   that set. `lint-and-unit` checks out full history so the commit half runs in CI.
4. **Gate E guard.** `hack/gate-e-guard.sh` runs first in the tag workflow's preflight, before any
   build or push, and refuses unless `docs/benchmarks.md` carries owner evidence a reader can
   re-derive: at least three physical nodes named, committed and executable reproduction script,
   non-empty results file, and a matching sha256. It refuses today, which is correct. `make gate-e`
   runs it locally and `docs/runbook.md` documents the required format.

### Gate C re-run — 2026-09-02 — PASS

The recorded Gate C evidence was stale after the descope and the four W5 remediations, so it was
re-run on the current candidate:

```sh
for scenario in manifest helm kustomize upgrade; do
  LOCAL_RWX_ACCEPTANCE_CLUSTER="local-rwx-gate-c-w5-$scenario" \
    ./test/packaging/acceptance.sh "$scenario"
done
```

Raw log: `.tmp/gate-c-w5.log`. All four scenarios passed on fresh three-node kind clusters that
were each deleted afterwards. Markers:

```text
INSTALL_OBJECTS_PASS hostpath=WaitForFirstConsumer agent=Ready proc=/proc telemetry=lease(bytes,path,time) agent_node_patch=no dedicated_rbac=create
ACCEPTANCE_PASS scenario=manifest
ACCEPTANCE_PASS scenario=helm
ACCEPTANCE_PASS scenario=kustomize
UPGRADE_PASS from=0.1.0 to=0.3.0 fsid=51996 consumer_uid=7170f902-647f-41f8-a263-979986e68112 restarts=0
ACCEPTANCE_PASS scenario=upgrade
```

The upgrade retained the shared export FSID, the consumer pod UID, and a restart count of zero
across the pinned v0.1.0 to v0.3.0 transition. `agent_node_patch=no` is a live RBAC check that the
agent ServiceAccount cannot patch Nodes, and the harness now asserts the agent's host mounts by
name and refuses a host `/` mount.

The first attempt failed on the `manifest` scenario: the harness asserted the agent's `/proc`
mount by volume index, and narrowing the agent's host access reordered that list. The assertions
are now name-based, which is what a mount-set change should not be able to silently defeat.

### Lifecycle e2e re-run — 2026-09-02 — PASS

```sh
LOCAL_RWX_E2E_CLUSTER=local-rwx-e2e-w5 ./test/e2e/run.sh
```

Raw log: `.tmp/e2e-w5.log`. Exit `0` with `ALL_E2E_CHECKS_PASS` on a fresh three-node kind cluster
that was deleted afterwards. 17 checks passed, including the two the descope and the W5 fixes
introduced:

- `dedicated mode is refused with an actionable event and creates no server` — a `mode: dedicated`
  PVC stays unbound, emits `ModeNotEnabled`, and produces no `local-rwx-ded-*` Deployment.
- the install check now waits on the per-node free-space **Lease** and asserts the Node object
  carries no `local-rwx.p10node.io/free-bytes` annotation, so the agent's loss of Node write
  access is verified live rather than only in the manifest.

The rest is unchanged behaviour: shared RWX across workers, hostpath WFFC with per-PV node
affinity, database advisory warning, Ganesha capability bounds, server restart with no `ESTALE`
and no consumer restart, idempotent controller restart, archive-on-delete both ways, Service
finalizer protection, refusal to replace a missing immutable endpoint, `--recover` at the recorded
ClusterIP, quiet NFSv4-only startup with no port 111, shared-server GC, and the documented
retain-and-rebind migration.

The experimental dedicated isolation suite (`LOCAL_RWX_E2E_DEDICATED=1`) was deliberately not run:
it is descoped, non-gating, and its result does not bear on this candidate.

### Remaining release blocker — 2026-09-02

Gate E only. It needs benchmark numbers measured on at least three physical nodes, which no CI
runner and no kind cluster can produce, and the owner has not provided authorized hardware.
`hack/gate-e-guard.sh` runs first in the tag workflow and refuses today, so a tag cannot publish
around it. Everything else on the current candidate is green:

| Gate | State                                                                          |
|------|--------------------------------------------------------------------------------|
| A    | PASS (W0, historical)                                                          |
| B    | PASS (W1, historical)                                                          |
| C    | PASS — re-run on this candidate, four scenarios incl. v0.1.0 to v0.3.0 upgrade |
| D    | descoped — dedicated mode left the supported surface; refusal asserted by e2e  |
| E    | BLOCKED — owner hardware required                                              |

No commit beyond the local branch, and no tag, image, chart, or release has been published.

**Superseded by the 2026-09-03 rescan below.** Source changed after this table was written,
so the Gate C row and the lifecycle e2e are stale evidence again, and the `golangci-lint`
claim in the 2026-09-02 non-cluster verification was wrong when it was made.

### Full source rescan — 2026-09-03

Every source file was read against `PLAN.md` without trusting this file. One recorded green
gate was false, four code defects were found, and four documents disagreed with the code.

#### A recorded green check was red

`golangci-lint run ./...` was recorded as `PASS (0 issues)` in the 2026-09-02 non-cluster
verification. On the committed candidate it exits `1` with four `errcheck` findings, three in
`test/packaging/gate_e_guard_test.go` and one in `test/packaging/manifest_equivalence_test.go`.
There is no `.golangci.yml`, so CI's `lint-and-unit` job would have failed on any push. The
three in the guard test were unchecked `os.Remove`/`os.Chmod` calls inside the mutators that
break one Gate E invariant per subtest: a mutator whose edit silently failed would have left
complete evidence in place and turned a refusal test into a pass. Each mutator now takes its
subtest's `*testing.T` and asserts its own edit landed. Lint is clean, verified with the
`go.mod` toolchain the CI job pins.

#### Code defects, each with a regression lock

1. **Node selection ignored its own free-space telemetry.** `internal/node.Select` broke ties
   between equal-volume nodes by reading `local-rwx.p10node.io/free-bytes` from the **Node
   object**, which the agent stopped writing when telemetry moved to a namespaced Lease. In
   production both sides parsed empty and every tie fell through to alphabetical order, so
   `PLAN.md` §5's "least-used node by volume count **and free space**" was silently half
   implemented — and an annotation written by anything else could still steer placement, which
   is exactly what `TestSelectIgnoresFreeSpaceAnnotationsOnTheNodeObject` says must not happen.
   The tie-break reads the lease report now.
   `TestSelectUsesReportedFreeSpaceToBreakEqualVolumeCounts` puts the **opposite** ranking on
   the Node objects, so reverting the fix fails the test.
2. **A dead Go copy of the server's export identity.** `internal/nfs` exported
   `LoadOrCreateSharedFSID` and `RenderConfig`, called by nothing but their own tests. The
   shipped implementations are `build/server/entrypoint.sh` and `build/server/ganesha.conf`, and
   the Go copies had already drifted from them (`RenderConfig` emits no `EXPORT_DEFAULTS`,
   `CLIENT`, or `LOG` block). Two tests therefore proved properties of code that never runs, on
   the single most `ESTALE`-sensitive value in the project. Both functions are deleted;
   `TestShippedGaneshaTemplateIsOneNFSv41ExportWithPersistentRecovery` and
   `TestServerEntrypointKeepsTheSharedExportFSIDStableAcrossRestarts` now read the files the
   image is built from, and the live behaviour stays covered by the Gate C upgrade scenario,
   which asserts the on-disk fsid is unchanged across a server image replacement.
3. **Directory-operation Jobs tolerated no taint.** They set `spec.nodeName` to the recorded
   data node, which bypasses `NoSchedule` but not `NoExecute` eviction. `Select` deliberately
   accepts a scheduler-selected tainted node for `hostpath` volumes — the consumer already
   proved it tolerates that node — so a `hostpath` PVC on a tainted node, or any transient
   `NoExecute` taint, could get its `mkdir` or archive evicted while a PVC operation waited on
   it. The Job pod now carries one unconditional `Exists` toleration, locked by
   `TestDirectoryJobReachesTheDataNodeThroughAnyTaint`.
4. **The controller Role granted `leases` twice**, read-only and then in full. Deduplicated in
   `deploy/generate/main.go` and `charts/local-rwx/files/install.tpl` together, so manifest,
   Kustomize base, and Helm equivalence still hold.

#### Plan and documentation corrected

- `PLAN.md` §1 advertised **ROX**. Dynamic provisioning always creates an empty directory, so a
  claim whose only access mode is read-only can never receive data: offering it would provision
  an unusable volume. §1 now says RWX/RWO, §3's `ro` lever is tied to adoption of existing data,
  and §14 records why.
- `docs/risks.md` still said "Gate D and release remain blocked", contradicting the 2026-09-02
  descope decision in the same repository.
- `docs/runbook.md` told the owner to point `GATE_E_REPRODUCE` at `hack/benchmark.sh`, which
  does not exist; the harness is `test/bench/run.sh`, and the section now says `make bench`
  generates the evidence and what it refuses.
- `docs/modes.md` told operators to set a Helm value `agent.storagePath`, which the chart does
  not define. `storageClass.path` is the single source for the StorageClass parameter, the
  agent's `--agent-storage-path`, and its host mount.

#### Static verification after the fixes

```text
gofmt -l $(git ls-files '*.go')   clean
go vet ./...                      PASS
go test ./... -count=1            PASS
golangci-lint run ./...           PASS (0 issues, go1.26.4 toolchain as pinned by CI)
make generate (twice)             deterministic, byte-identical
make build                        PASS
bash -n / sh -n on every script   PASS
git diff --check                  clean
```

#### Gate state after the rescan

| Gate | State                                                                                       |
|------|---------------------------------------------------------------------------------------------|
| A    | PASS (W0, historical)                                                                       |
| B    | PASS (W1, historical)                                                                       |
| C    | STALE — source changed; re-run required on this candidate                                   |
| D    | descoped — dedicated mode left the supported surface; refusal asserted by e2e                |
| E    | BLOCKED — hardware offered by the owner is not reachable yet (sshd is not listening on it)  |

**Superseded by the sections below.** Re-running the lifecycle e2e on this candidate found
two further defects, and the owner answered the Gate E hardware question.

### Lifecycle e2e re-run found a controller crash loop — 2026-09-03

```sh
LOCAL_RWX_E2E_CLUSTER=local-rwx-e2e-rescan \
  LOCAL_RWX_E2E_RESULTS=.tmp/e2e-rescan ./test/e2e/run.sh
```

Raw log: `.tmp/e2e-rescan/run.log`. Twelve checks passed, then the `--recover` step failed:

```text
PASS: ordinary provisioning refuses to replace a missing immutable endpoint
deployment.apps/local-rwx-controller patched
Waiting for deployment "local-rwx-controller" rollout to finish: 0 of 1 updated replicas are available...
error: timed out waiting for the condition
```

The controller was in `CrashLoopBackOff` with four restarts. Its logs are conclusive:

```text
successfully acquired lease local-rwx-server/local-rwx-controller.p10node.io
recovered immutable NFS endpoints from PV annotations
error   run controller-runtime manager
        reconcile NFS server images for release upgrade: preflight NFS server Deployment
        local-rwx-...-worker before image reconciliation: NFS server Deployment ... has no
        available replica; restore the server before provisioning
```

Two independent defects, neither introduced by the rescan, and the second is what turned the
first into a wedge.

1. **`--recover` restarted a healthy NFS server.** `ensure()` built one annotation map holding
   the endpoint's immutable identity *and* the mutable `provisioning-since` lease, then handed
   it to the Service, the Deployment, and the Deployment's **pod template**. Any reconciliation
   of an existing endpoint therefore changed the pod template and triggered a Recreate rollout —
   an outage for every consumer on that node, during the one operation whose purpose is to
   restore service, and in direct contradiction of the shipped guarantee that an image upgrade
   is "a pause, not an outage". `GarbageCollectShared` only ever reads that lease from the
   Service, so the Deployment now carries identity only.
2. **One unavailable endpoint exited the controller process.** Image reconciliation runs at
   leader start and treated "no available replica" as fleet-wide drift, so `manager.Start`
   returned and `os.Exit(1)` ran. Combined with defect 1 the loop fed itself: each restart
   recovered, restarted the server, saw zero available replicas, and died. On its own the same
   code means a single dead node stops provisioning, garbage collection and recovery for the
   whole cluster until that node returns. Unavailability is now typed as a liveness condition:
   the endpoint keeps its image, is named in a log line, and is reconciled at the next
   leadership acquisition. Configuration drift still fails the fleet before any mutation.

Regression locks: `TestRecoverRestoresTheServiceWithoutRestartingAHealthyServer`,
`TestReconcileServerImagesSkipsAnUnavailableEndpointInsteadOfStoppingTheController`, and
`TestReconcileServerImagesStillFailsClosedOnDriftBesideAnUnavailableEndpoint`, which proves the
skip did not widen into masking drift.

This is the second time in one session that a recorded green result did not survive being
re-run. Both the `golangci-lint` claim and this e2e check had been recorded as passing.

### Gate E answered — 2026-09-03 — no benchmark published

The owner provided three hosts and confirmed they are **three virtual machines on one physical
host**. That fails both facts `PLAN.md` §3's argument rests on: the cross-node rows would never
leave that host, and the three "one local fsync" write paths would contend on one device.
`test/bench/run.sh` step 0 would disqualify it, and describing it honestly would trip the
guard's own `single host` rejection. No number is published.

The hosts were not reachable in any case — they answer ICMP but refuse TCP 22, so no cluster
was built on them and nothing was measured there. That does not change the disposition: even
reachable, a single-host VM set cannot produce publishable cross-node latency.

#### Gate E became a claim gate

The candidate had made itself unreleasable. `PLAN.md` §9 and §14 both put real-hardware
benchmarks after v0.3, while `.github/workflows/release.yaml` ran `hack/gate-e-guard.sh` first
and that guard refused any tag without `docs/benchmarks.md`. Those two rules cannot both hold,
and `FINISH.md` §7 had already written down the right one — "or the report states plainly that
no hardware was available and no numbers were produced". The guard was the piece that had not
caught up.

`docs/benchmarks.md` is now mandatory either way and declares which state the release is in:

```text
GATE_E_STATUS: NO_PUBLISHED_BENCHMARK
GATE_E_REASON: the hardware offered for measurement is three virtual machines on one physical
host, so the cross-node rows would never leave that host and all three "local disk" write paths
would contend on one device ...
```

With that declaration the guard refuses unless the reason is present, no evidence field and no
`docs/benchmarks.csv` accompany it, and no performance figure appears in `docs/benchmarks.md`,
`README.md`, or `docs/comparison.md` — a reported percentile, a latency with a sub-second unit,
a throughput rate, or an "N times faster" ratio. Durations in seconds are ignored so a
`--timeout=120s` in the quickstart is not a claim. The four-field owner-evidence path is
unchanged, and a qualifying `make bench` run overwrites the declaration with it.

Nine subtests lock the refusals, and `TestGateEGuardAcceptsTheCommittedRepositoryState` runs the
guard against the real tree in `go test ./...`, so a performance claim added to the README later
fails CI rather than waiting for a tag.

```text
$ make gate-e
GATE_E_NO_CLAIM_PASS the hardware offered for measurement is three virtual machines on one
physical host, ...
```

### Lifecycle e2e re-run after the fixes — 2026-09-03 — PASS

```sh
LOCAL_RWX_E2E_CLUSTER=local-rwx-e2e-rescan2 \
  LOCAL_RWX_E2E_RESULTS=.tmp/e2e-rescan2 ./test/e2e/run.sh
```

Raw log: `.tmp/e2e-rescan2/run.log`. Exit `0`, `ALL_E2E_CHECKS_PASS`, 17 checks on a fresh
three-node kind cluster with Calico v3.31.6, deleted afterwards. The check that failed before
now passes on a live cluster:

```text
PASS: ordinary provisioning refuses to replace a missing immutable endpoint
PASS: --recover recreates the deleted Service at the PV-recorded ClusterIP and restores mounts
```

The other sixteen are unchanged behaviour: one-manifest install with the agent's free-space
Lease and a clean Node object, shared RWX across workers through the Service ClusterIP,
hostpath WFFC with per-PV node affinity, the dedicated-mode refusal, the database advisory
warning, Ganesha capability bounds, server restart with no `ESTALE` and no consumer restart,
idempotent controller restart, archive-on-delete both ways, Service finalizer protection,
quiet NFSv4-only startup with no port 111, shared-server GC in both directions, and the
documented retain-and-rebind migration.

The experimental dedicated isolation suite (`LOCAL_RWX_E2E_DEDICATED=1`) was deliberately not
run: it is descoped, non-gating, and its result does not bear on this candidate.

### Gate C re-run after the fixes — 2026-09-03 — PASS

```sh
for scenario in manifest helm kustomize upgrade; do
  LOCAL_RWX_ACCEPTANCE_CLUSTER="local-rwx-gate-c-rescan-$scenario" \
    ./test/packaging/acceptance.sh "$scenario"
done
```

Raw log: `.tmp/gate-c-rescan.log`. Four fresh three-node kind clusters, each deleted afterwards;
`kind get clusters` then returned `No kind clusters found.`

```text
INSTALL_OBJECTS_PASS hostpath=WaitForFirstConsumer agent=Ready proc=/proc telemetry=lease(bytes,path,time) agent_node_patch=no dedicated_rbac=create
ACCEPTANCE_PASS scenario=manifest
ACCEPTANCE_PASS scenario=helm
ACCEPTANCE_PASS scenario=kustomize
UPGRADE_PASS from=0.1.0 to=0.3.0 fsid=8263 consumer_uid=460062e1-ed80-4c59-a2a6-9cb0fa3aa77d restarts=0
ACCEPTANCE_PASS scenario=upgrade
GATE_C_PASS 2026-09-02T22:19:37Z
```

The upgrade scenario matters most here because it drives `ReconcileServerImages` against a
Deployment built by the pinned v0.1.0 commit — the exact code path this session changed. It
retained the shared export FSID, the consumer pod UID and a restart count of zero across the
transition, with no `ESTALE`.

### Static verification on the final candidate — 2026-09-03

```text
gofmt -l $(git ls-files '*.go')    clean
go vet ./...                       PASS
go test ./... -count=1             PASS (8 packages)
golangci-lint run ./...            PASS (0 issues, go1.26.4 toolchain as CI pins)
make generate (twice)              deterministic
make build                         PASS
helm lint charts/local-rwx         PASS
make gate-e                        GATE_E_NO_CLAIM_PASS
bash -n / sh -n on every script    PASS
git diff --check                   clean
GENERATION_FINGERPRINT=e5b576226c00574526bc47681abf850d358556a30ef629e80d4a8d492917c413
```

### Release state — 2026-09-03

| Gate | State                                                                                    |
|------|--------------------------------------------------------------------------------------------|
| A    | PASS (W0, historical)                                                                    |
| B    | PASS (W1, historical)                                                                    |
| C    | PASS — re-run on this candidate, four scenarios incl. the v0.1.0 to v0.3.0 upgrade        |
| D    | descoped — dedicated mode left the supported surface; refusal asserted by e2e             |
| E    | PASS as a claim gate — no benchmark published, reason committed, no perf figure anywhere  |

No technical gate blocks a v0.3.0 tag any more. What remains is a decision, not a test: the
project name was still recorded as a provisional lead decision at the time this table was
written. It was confirmed as `local-rwx` on 2026-09-03.

No commit beyond the local branch, and no tag, image, chart, or release has been published.

### First install on real nodes — 2026-09-03

The owner opened SSH to the three hosts. They are x86-64 KVM guests, Ubuntu 24.04.4, kernel
6.8.0-138, 4 vCPU, 5.8 GiB RAM, one 15 GiB **rotational** `QEMU HARDDISK` each, on one physical
host. A three-node k3s 1.36.4 cluster was built on them (flannel VXLAN, kube-proxy iptables),
images cross-built for `linux/amd64` and imported into each node's containerd, and
`deploy/manifest/local-rwx.yaml` applied unchanged.

This is the project's first install outside kind, and it found two defects that kind cannot
reproduce, because `test/e2e/run.sh` installs `nfs-common` as a setup step and therefore never
boots a stock node.

#### The zero-config install could not provision anything

The nodes started without an NFS client, which is the state a real Ubuntu node is in. The
agent behaved exactly as `PLAN.md` §10 promises:

```text
NODE       TYPE      REASON                 MSG
s5-rwx-1   Warning   NFSClientUnavailable   mount.nfs is missing; install nfs-common (Debian/Ubuntu) or nfs-utils (RHEL/Fedora) on this node
s5-rwx-2   Warning   NFSClientUnavailable   ...
s5-rwx-3   Warning   NFSClientUnavailable   ...
```

Free bytes were zeroed, the floor refused placement, no PV was created, and no mount hung.
Then `apt-get install nfs-common` was run on all three nodes — and nothing changed:

```text
s5-rwx-1 mount.nfs=/usr/sbin/mount.nfs nfs4=0
s5-rwx-2 mount.nfs=/usr/sbin/mount.nfs nfs4=0
s5-rwx-3 mount.nfs=/usr/sbin/mount.nfs nfs4=0
```

`/proc/filesystems` lists `nfs4` only once the module is loaded, and the kernel loads it on the
first real mount. `modprobe nfsv4` made it appear. So the preflight was calling a fully capable
node unsupported, and the free-space floor was then refusing every volume on the cluster: a
zero-config installer that provisions nothing on the distribution its own troubleshooting guide
targets. The preflight now also accepts an `nfsv4` module installed for the running kernel,
read through the agent's existing read-only `/proc` and `/usr` mounts. It still loads nothing.

#### The failure was reported as the wrong problem

Because a failed preflight is signalled by publishing zero free bytes, the PVC said this on
nodes with 13 GB free:

```text
Warning  NoStorageNode  no eligible storage node reports at least 1073741824 free bytes;
                        free disk space, lower StorageClass parameter minFreeBytes, or repair
                        the local-rwx agent
```

The agent now publishes the reason on its lease and clears it on recovery, and placement quotes
it. Verified live by hiding `mount.nfs` on one node:

```text
Warning  NoStorageNode  requested node "s5-rwx-2" cannot be used: node s5-rwx-2 failed its
                        local-rwx node preflight: mount.nfs is missing; install nfs-common
                        (Debian/Ubuntu) or nfs-utils (RHEL/Fedora) on this node
```

Restoring the file cleared the reason within one agent tick and the blocked PVC bound on that
node with no operator action.

#### What the real cluster proved

- **Zero-config install works on k3s.** One manifest, both StorageClasses, agent and controller
  Ready. `/sbin` being a symlink to `/usr/sbin` under usrmerge did not break the agent's
  `hostPath: {type: Directory}` mounts.
- **§5.1 holds outside kind.** `ClusterIP:2049` is reachable from the **host network namespace**
  on all three nodes, and the Service DNS name is *not* resolvable there. That is the whole
  reason `PV.spec.nfs.server` records an address.
- **Cross-node RWX.** Two consumers, both on nodes remote from the data node, shared one PVC.
  The client mount was
  `10.43.154.17:/export/pvc-... type nfs4 (rw,noatime,nodiratime,vers=4.1,...,hard,proto=tcp,sec=sys)`
  — the StorageClass options reached the kernel unchanged.
- **Server restart is a pause.** FSID `14874` before and after, reads resumed, a write
  succeeded, both consumer pod UIDs and restart counts unchanged, and no `ESTALE` in pod logs or
  `dmesg`.
- **hostpath WFFC.** A 3-replica StatefulSet got three distinct PVs, one per node, each PV's
  node affinity matching where the scheduler actually placed its pod.

#### Gate E, measured rather than argued

`test/bench/run.sh --smoke` was run against the cluster. Step 0 disqualified it on evidence:

```text
DISQUALIFIED: s5-rwx-1 has no non-rotational nvme device; a network block device makes the local-fsync comparison meaningless
DISQUALIFIED: s5-rwx-1 shows 4% steal time; p99 would measure the neighbours
DISQUALIFIED: s5-rwx-2 has no non-rotational nvme device; ...
DISQUALIFIED: s5-rwx-3 has no non-rotational nvme device; ...
hardware NOT qualified — results will not be publishable
```

The declaration in `docs/benchmarks.md` is therefore backed by measurement, not by the owner's
description alone.

Two things about the harness itself came out of this run:

1. **It had never measured anything.** Every `fio` JSON in every recorded run, including the
   ones committed under `.tmp/`, was zero bytes: `--latency_percentiles=1` is not a fio option
   and fio 3.39 exits on it. Gate E therefore had a second blocker that had never surfaced,
   because the harness had only ever run on hardware step 0 rejected first. With the flag
   removed the first job produced a 6747-byte JSON and a real row.
2. **Its round-trip check cannot see co-located VMs.** The three guests measured 0.47ms between
   each other, well above the 0.03ms floor. Only the disk and steal checks caught this cluster.
   `test/bench/README.md` no longer implies otherwise.

Numbers from this cluster are development observations on disqualified hardware. They are not
published, not quoted, and not benchmark results.

### Real-cluster lifecycle checks — 2026-09-03

Run against the same k3s cluster after the two preflight fixes were rebuilt and imported.

**Ganesha's capability profile is not kind-specific.** `docs/security.md` warns that the
containerd baseline is runtime-specific and must be re-verified elsewhere. On k3s's
containerd 2.3.4 the masks are identical to the ones the kind e2e asserts, and startup is
clean:

```text
CapBnd: 00000000a90425ff
CapEff: 00000000a80425ff        (SYS_RESOURCE dropped post-init, no SYS_ADMIN)
runtime: containerd://2.3.4-k3s1.36
D-Bus / Kerberos / rpcbind noise lines: 0
rpcbind port 111 listener: none
```

**Archive-on-delete.** Deleting the PVC moved the data instead of removing it, and the
archive still contained the line written after the server restart:

```text
/var/lib/local-rwx/archived-lrwx-test-shared-20260902T231829Z
content=k3s-cross-node-1788389923 recovered
original_gone=yes
```

**Endpoint protection and `--recover`, on real hardware.** Deleting the load-bearing Service
was held by its finalizer with UID and ClusterIP unchanged. After forcibly removing the
protection, ordinary provisioning refused to paper over it:

```text
Warning  ServerUnavailable  cannot validate immutable NFS endpoint on node s5-rwx-2: NFS Service
                            local-rwx-s5-rwx-2 is missing while existing PVs still reference
                            ClusterIP 10.43.138.2; run the controller once with --recover before
                            provisioning another PVC
```

`--recover` then restored it, and this is the path that crash-looped earlier in the session:

```text
controller restarts        0
recovered_ip               10.43.138.2   (matches the address recorded on the PVs)
blocked PVC                Bound
server pod age             ~30 min, unchanged by recovery
server ReplicaSets         1             (a Recreate rollout would have added one)
pod template annotations   node, path, root-squash only — no provisioning-since
```

Both fixes are confirmed on a real cluster: the controller survives recovery, and recovery no
longer restarts a healthy server.

**Metrics.** The controller serves 39 `local_rwx_*` series plus the provisioner's own on
`:8080`, and the agent serves `local_rwx_agent_free_bytes` and
`local_rwx_agent_nfs_preflight_ok` on `:8082`. An earlier probe of the controller returned
nothing; that was the probe pod being rejected by the `restricted` Pod Security label on
`local-rwx-system`, not a missing endpoint.

**Idle-server GC was not re-run here.** It is pure API-object logic with no host or kernel
dependency, and the kind e2e exercises both directions of it on every run.

### Benchmark harness, first successful run — 2026-09-03

```sh
KUBECONFIG=... LOCAL_RWX_BENCH_CONTEXT=k3s-rwx ./test/bench/run.sh --smoke
```

Raw log: `.tmp/k3s/bench-smoke2.log`, results `.tmp/bench-k3s2/`. After removing the invalid
`--latency_percentiles=1` flag the harness completed the whole smoke matrix:

```text
fio failures      0        (every previous run: every job failed, every JSON 0 bytes)
result rows       60
measured          hostpath/local, local-path/local, local-rwx-shared/local, local-rwx-shared/remote
verdict           hardware NOT qualified — results will not be publishable
outcome           BENCH_COMPLETE_UNPUBLISHED; docs/benchmarks.csv not created, docs/ unchanged
```

This is the first time the Gate E harness has measured anything, and it correctly refused to
publish. The numbers are development observations on disqualified hardware and appear nowhere
outside `.tmp/`.

### Release state — 2026-09-03, after real-hardware testing

| Gate | State                                                                                      |
|------|----------------------------------------------------------------------------------------------|
| A    | PASS (W0, historical)                                                                      |
| B    | PASS (W1, historical)                                                                      |
| C    | PASS — four packaging scenarios on this candidate, incl. the v0.1.0 to v0.3.0 upgrade       |
| D    | descoped — dedicated mode left the supported surface; refusal asserted by e2e               |
| E    | PASS as a claim gate — no benchmark published, and the refusal is now measured, not argued  |

The k3s row of `PLAN.md` §12's distribution matrix has recorded evidence for the first time.
Every other row stays open.

The project name was confirmed as `local-rwx` on 2026-09-03, which was the last open
decision.

No commit beyond the local branch, and no tag, image, chart, or release has been published.

### Gates re-run after the preflight fixes — 2026-09-03 — PASS

The preflight and node-selection changes made the previous run's evidence stale, so both
cluster gates were run again on the final candidate.

```sh
LOCAL_RWX_E2E_CLUSTER=local-rwx-e2e-final2 LOCAL_RWX_E2E_RESULTS=.tmp/e2e-final2 ./test/e2e/run.sh
for scenario in manifest helm kustomize upgrade; do
  LOCAL_RWX_ACCEPTANCE_CLUSTER="local-rwx-gate-c-final-$scenario" \
    ./test/packaging/acceptance.sh "$scenario"
done
```

```text
ALL_E2E_CHECKS_PASS                     17 checks, exit 0
ACCEPTANCE_PASS scenario=manifest
ACCEPTANCE_PASS scenario=helm
ACCEPTANCE_PASS scenario=kustomize
UPGRADE_PASS from=0.1.0 to=0.3.0 fsid=54534 consumer_uid=e7195497-c6d6-41bd-841f-a7431cb1d452 restarts=0
ACCEPTANCE_PASS scenario=upgrade
GATE_C_PASS 2026-09-02T23:54:36Z
```

Every cluster was deleted; `kind get clusters` returns `No kind clusters found.` The first
attempt at the e2e failed while pulling `docker/dockerfile:1` from Docker Hub — a registry
timeout, not a candidate failure — and is recorded here so the retry is not mistaken for a
first run.

Static gates on the same tree: `gofmt` clean, `go vet` PASS, `go test ./...` PASS,
`golangci-lint run ./...` 0 issues, `helm lint` PASS, `make gate-e` `GATE_E_NO_CLAIM_PASS`,
`make verify` no diff.

### Name confirmed, and what is left — 2026-09-03

The owner confirmed `local-rwx`. That was the last item on this file's open-questions list, and
it required no change: the name was already used by the module path, both images, both
StorageClasses, and the API group. `PLAN.md` §10's naming risk is closed and §12's
compatibility boundary now covers it — renaming any of those after a release strands existing
volumes, so it is a breaking change, not a rebrand.

| Gate | State                                                                                     |
|------|---------------------------------------------------------------------------------------------|
| A    | PASS (W0, historical)                                                                     |
| B    | PASS (W1, historical)                                                                     |
| C    | PASS — four packaging scenarios on the final candidate, incl. the v0.1.0 to v0.3.0 upgrade |
| D    | descoped — dedicated mode left the supported surface; refusal asserted by e2e              |
| E    | PASS as a claim gate — no benchmark published, and the refusal is measured                 |

Open questions: none.

**Nothing has been published.** No tag, no image, no chart, no push; every commit is local.
`.github/workflows/release.yaml` runs on a `v*` tag and would build multi-arch images, sign
them with cosign, push the chart to GHCR, and create a GitHub release. That is an outward-facing
action nobody has authorized, so it has not been taken. A release now would need, in order: a
decision to publish, `git push` of the branch, and `git tag v0.3.0 && git push --tags`, with
the tag matching `charts/local-rwx/Chart.yaml` — the workflow rejects a mismatch, and
`hack/gate-e-guard.sh` runs before anything is built.
