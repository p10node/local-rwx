# Agent worker prompts

Prompts to hand to implementation agents for [agents/PLAN.md](PLAN.md). One worker = one prompt.
Every prompt is self-contained: paste **§0 Preamble + the worker's section** as a single message.

Order and parallelism:

```
W0 spike ──> W1 controller MVP ──┬──> W2 packaging      (parallel after W1 skeleton exists)
                                 ├──> W3 modes          (needs W1 merged)
                                 └──> W4 benchmarks     (needs W1 + W3)
W5 review runs against every PR.
```

## 0. Preamble — paste at the top of every worker prompt

```text
PROJECT: local-rwx — a Kubernetes storage provisioner giving ReadWriteMany volumes from
local node disks, via NFS-Ganesha. Simpler than Longhorn (no replication), one step past
local-path (which is RWO only). Repo root: the current working directory. Read agents/PLAN.md
first and treat it as the spec; it is authoritative over your own preferences.

STACK (already decided, do not relitigate):
- Go, controller-runtime + sigs.k8s.io/sig-storage-lib-external-provisioner/v10
- NFS-Ganesha in a pod, NFSv4.1 ONLY, single port 2049/TCP. No v3, no rpcbind/statd/mountd.
- In-tree `nfs` PV source. No CSI driver until M4.
- Images ghcr.io/p10node/local-rwx-{controller,server}, multi-arch amd64 + arm64.

NON-NEGOTIABLE CORRECTNESS RULES (agents/PLAN.md §5). Violating any of these is a broken product,
not a style issue:
1. PV.spec.nfs.server MUST be the Service ClusterIP, never a DNS name — kubelet mounts from
   the host network namespace and cannot resolve cluster DNS.
2. PV.spec.nfs is immutable, so the Service is load-bearing state. Put a finalizer on the
   Service and the server Deployment; record the ClusterIP in a PV annotation.
3. Every export gets a stable fsid. Dedicated-mode FSIDs derive from the PV UID. Shared mode
   has one export for many PVs, so generate its server FSID once and persist it on the backing
   hostPath; never derive the shared export identity from one PV. A restart must not produce
   ESTALE.
4. Ganesha's NFSv4 recovery state persists on the backing hostPath.
5. `shared` mode = ONE export + subdir per PVC. Provisioning must never reconfigure,
   reload, or restart Ganesha.
6. The server pod is pinned to the node holding the data, with a PDB and
   priorityClassName: system-cluster-critical.
7. The server needs CAP_DAC_READ_SEARCH + CAP_SYS_RESOURCE. Never `privileged: true`.
   M0 proved that Pod Security `baseline` rejects both these capability additions and the
   required hostPath. Ship a dedicated namespace with PSS `privileged` enforcement (or an
   equivalent PSA exemption), while keeping the container explicitly non-privileged,
   `allowPrivilegeEscalation: false`, and RuntimeDefault seccomp.

HOUSE RULES:
- Zero-config must keep working: `kubectl apply` one file, then a RWX PVC binds, with no
  user input. Any new knob gets a working default.
- Unprivileged by default. Anything needing CAP_SYS_ADMIN is opt-in and off by default.
- No fabricated performance numbers anywhere — in code comments, docs, or commit messages.
  A number ships only if a committed script reproduces it.
- Errors reach the user as Kubernetes Events on the PVC, in plain language naming the fix.
  "permission denied" is not an acceptable user-facing error.
- Small, reviewable commits. Conventional commit messages.
- If the plan is wrong, say so in your report and propose the change; do not silently
  diverge from it.

REPORT BACK: what you built, the exact commands you ran to verify it, their real output,
and anything you could not finish. Never claim a test passed without pasting its output.
```

## W0 — Data-path spike (1–2 days, blocks everything)

```text
GOAL: prove the data path before any controller code exists. If Ganesha in a pod cannot
serve RWX off a hostPath cleanly, the whole plan changes — find that out now, cheaply.

BUILD:
1. build/server/Dockerfile — nfs-ganesha, pinned version, multi-arch, VFS FSAL, NFSv4.1
   only, exporting /export. Keep it as small as you reasonably can and record the final
   image size.
2. build/server/ganesha.conf template — v4.1 only, one export of /export, explicit fsid,
   recovery state under /export/.local-rwx/ganesha-recov, root_squash on.
3. hack/spike/ — kind config for a 3-node cluster, plus manifests: the server Deployment
   (nodeAffinity onto one node, hostPath /var/lib/local-rwx, the two capabilities, no
   privileged), a Service on 2049/TCP, a PV using the Service ClusterIP, a PVC, and two
   consumer Deployments forced onto two different nodes.
4. hack/spike/run.sh — creates the cluster, applies everything, runs the checks below,
   prints PASS/FAIL per check, exits non-zero on failure.

CHECKS THAT MUST PASS (this is the deliverable, not the yaml):
a. Two pods on two different nodes mount the same PVC RWX. Pod A writes, pod B reads it.
b. Locking works across nodes: `flock` from both pods, second blocks until first releases.
c. Kill the Ganesha pod. After it comes back on the same node, both consumer pods keep
   working WITHOUT restarting. No ESTALE in their logs. This is the fsid test — if it
   fails, fix the fsid before continuing.
d. Kubelet can mount using the ClusterIP from the host netns. Also record what happens
   with a DNS name instead, so the docs can state it as fact.
e. Data survives deleting and recreating the server Deployment (Service untouched).

MEASURE AND WRITE DOWN (raw numbers, no marketing):
- Ganesha pod RSS at idle and under a 4k fio load.
- fio 4k randread/randwrite p50/p95/p99 from a pod on the data node and from a remote node.
- Same fio against a plain hostPath volume, as the ceiling.

OUT OF SCOPE: no Go code, no controller, no Helm, no CSI. Yaml and shell only.

DELIVERABLE: the files above plus docs/spike-results.md containing the check results, the
measurements, and an explicit recommendation — proceed, or change the plan (say how).
```

## W1 — Controller MVP (v0.1.0)

```text
GOAL: ship M1 from agents/PLAN.md §9. A user applies one manifest, creates a RWX PVC, and gets a
working shared volume. Depends on W0 having passed.

BUILD:
- cmd/controller/ — leader-elected Deployment, healthz/readyz, structured logging, --version.
- internal/provisioner/ — PVC -> pick node -> ensure server -> mkdir subdir -> create PV.
  Delete -> archive or remove.
- internal/nfs/ — server Deployment + Service reconcile, finalizers, ClusterIP bookkeeping,
  export config rendering.
- internal/node/ — node selection: `local-rwx.p10node.io/storage=true` label, else any
  schedulable node; explicit override via StorageClass `nodeName` param or the PVC
  annotation `local-rwx.p10node.io/node`.
- deploy/manifest/local-rwx.yaml — dedicated server namespace (PSS privileged enforcement,
  but explicitly non-privileged server containers), RBAC, controller, StorageClass,
  NetworkPolicy example. Generated, with the generator committed.

BEHAVIOUR:
- StorageClass params: mode=shared (only mode this milestone), path=/var/lib/local-rwx,
  archiveOnDelete=true, rootSquash=true.
- reclaimPolicy Delete + archiveOnDelete=true -> move to archived-<ns>-<pvc>-<timestamp>/.
  Deleting user data must be a deliberate act.
- Every failure path emits an Event on the PVC saying what is wrong and what to do.
- Metrics endpoint with: volumes by state, provision/delete latency, reconcile errors.

TESTS — required, and the e2e ones are what actually matter:
- Unit tests for node selection, path building, dedicated fsid derivation, persisted shared
  export fsid reuse, and archive naming.
- test/e2e on kind, 3 nodes, asserting:
  * RWX PVC binds and two pods on different nodes share it
  * server restart -> no ESTALE, no pod restart needed (W0 check c, now automated)
  * PVC delete with archiveOnDelete=true keeps the data, and with false removes it
  * controller restart mid-provision does not duplicate or orphan resources
  * deleting the Service is blocked by the finalizer while PVs still reference it
- CI runs unit + e2e on every PR.

DO NOT: implement dedicated/hostpath modes, capacity enforcement, CSI, or Helm here.
Those are W2 and W3. Keep this milestone small enough to actually finish.
```

## W2 — Packaging and release (parallel with W3)

```text
GOAL: all three install paths from agents/PLAN.md §7 work from a clean cluster, and a tagged
release produces everything automatically.

BUILD:
- charts/local-rwx/ — Helm chart. Values for image tags, storage path, node selector,
  resources, mode defaults, PSA label, NetworkPolicy toggle. `helm template` output must
  match the plain manifest for equivalent values; add a test asserting that.
- deploy/kustomize/{base,overlays/{default,k3s,talos}}.
- .github/workflows/ci.yaml — lint, unit, e2e on kind, chart lint, `kubectl apply --dry-run`
  on the generated manifest.
- .github/workflows/release.yaml — on tag: multi-arch images to ghcr.io, the all-in-one
  manifest attached to the GitHub release, chart pushed to oci://ghcr.io/p10node/charts,
  SBOM, cosign signatures, generated changelog.

ACCEPTANCE — run each on a fresh kind cluster and paste the output:
1. kubectl apply -f <released manifest URL or local file>, then a RWX PVC binds.
2. helm install from the local chart, same result.
3. kustomize build deploy/kustomize/base | kubectl apply -f -, same result.
4. helm upgrade from the previous chart version keeps existing PVs mounted and working.
   This one matters most — an upgrade that breaks live volumes is the worst bug we can ship.

DO NOT invent new configuration knobs. Expose what the controller already supports.
```

## W3 — `dedicated` and `hostpath` modes (v0.2.0)

```text
GOAL: complete the mode set so one StorageClass family covers the whole cluster
(agents/PLAN.md §4). Depends on W1.

BUILD:
- mode=dedicated: one Ganesha Deployment + Service per PVC, same finalizer and ClusterIP
  discipline as shared. Correct GC when the PVC goes away. Verify the pod count scales as
  expected and document the per-volume memory cost measured, not guessed.
- mode=hostpath: no NFS at all. A node-local PV with nodeAffinity, RWO. This is the mode
  for MongoDB, Redis, Postgres, Kafka — apps that already replicate themselves and must not
  pay storage-level replication. Must be a drop-in alternative to local-path-provisioner.
- Warning Event when a PVC targeting an NFS-backed class carries a known-database label
  (app.kubernetes.io/name in mongodb, redis, postgresql, mysql, mariadb, etcd), pointing at
  hostpath mode. A HINT ONLY — never block provisioning on a heuristic.
- local-rwx-agent DaemonSet: preflight that `mount.nfs` exists and reports NFSv4 support,
  emitting a clear Event and a metric when it does not; report free space per node for
  selection.

TESTS: e2e per mode; a StatefulSet with 3 replicas on hostpath mode each getting its own
volume; dedicated-mode volumes proven isolated by NetworkPolicy.

DOCS: docs/modes.md with the workload table from agents/PLAN.md §4, and the database-on-NFS
warning stated plainly with the reason (WiredTiger unsupported on remote filesystems;
Postgres/SQLite fsync and locking hazards over NFS).
```

## W4 — Benchmark harness (does not block v0.3.0)

```text
GOAL: produce Gate E evidence — replace agents/PLAN.md §3's hypothesis table with measured numbers,
or correct §3 where reality disagrees. Gate E gates the CLAIM, not the release: with
docs/benchmarks.md declaring GATE_E_STATUS: NO_PUBLISHED_BENCHMARK and a reason, v0.3.0 can
ship carrying no performance figure at all. Run this worker only when qualifying hardware
exists. Depends on W1 + W3, both merged.

STEP 0 — QUALIFY THE HARDWARE BEFORE MEASURING ANYTHING. Report and STOP if it fails.

The product's central claim (agents/PLAN.md §3) is "one local fsync" versus Longhorn's "fsync on
every replica, ack = slowest one". Three things break that measurement, in order of how
badly:

1. Storage that is not node-local. If the node's disk is network block storage (Ceph, EBS
   and equivalents), the "local" fsync is already a network round trip and the write/fsync
   row measures nothing real. Verify per node:
     lsblk -d -o NAME,ROTA,MODEL,TRAN     # expect TRAN=nvme, ROTA=0, not a virtual model
     cat /sys/block/<dev>/queue/rotational
2. Shared or burstable vCPU. The deliverable is p99, and steal time is p99 noise. Verify
   under load on every node:
     vmstat 1 30                          # the st column must stay ~0
3. Nodes sharing one physical host. Then "cross-node" traffic never leaves the box and the
   run is kind with extra steps. Verify pairwise:
     ping -c 100 -i 0.01 <other node>     # same-host is typically <0.05ms; suspect it

Virtual machines are acceptable if and only if all three hold. Bare metal removes all three
at once and is the safer choice. Also required: root on each node (drop_caches), nfs-common
or nfs-utils on all three, open-iscsi for Longhorn, and roughly 100GB free per node.

BUILD test/bench/:
- One executable entrypoint, one command, committed. It must record cluster facts into the
  results automatically: node model, kernel, CNI, disk model and transport, vCPU type, and
  the measured inter-node RTT and steal time from step 0. A reader must be able to judge the
  hardware from the results file alone.
- Matrix: hostPath (ceiling) | local-path (RWO floor) | local-rwx shared | Longhorn RWX 3
  replicas | Longhorn RWX 1 replica. The 1-replica row isolates NFS overhead from
  replication cost — do not omit it, it is what makes the comparison honest.
- `mode: dedicated` is DESCOPED from the supported surface and is off by default. Measure it
  only if you also label the row experimental and note that it required --enable-dedicated.
  Never present it as a supported mode or as an isolation boundary.
- Workloads: fio 4k randread, 4k randwrite, 1M seqread, iodepth 1 and 32, with
  --latency_percentiles; plus a small-file metadata test (ls -R over 100k files).
- Placement: consumer on the data node AND on a remote node. Report both.
- Cold-cache discipline: drop_caches between runs, on both client and server. Also run a
  deliberately warm-cache pass — the cache-hit row where local-rwx and Longhorn are equal
  must be published, not hidden.
- Report p50/p95/p99. Never report averages.
- Emit machine-readable results (CSV) alongside the prose.

DELIVERABLE — it must satisfy the Gate E guard, which the tag workflow runs first:
- docs/benchmarks.md with methodology, the results table, and these four exact lines:
    GATE_E_HARDWARE: <node count, CPU, disk, network, and how step 0 was verified>
    GATE_E_RESULTS: <repo-relative path to the committed CSV>
    GATE_E_RESULTS_SHA256: <sha256 of that file>
    GATE_E_REPRODUCE: test/bench/run.sh
- `make gate-e` must exit 0. Read docs/runbook.md "Gate E evidence for a tagged release"
  for the exact contract before you start.
- Describe the hardware truthfully. The guard rejects kind, minikube, simulated and similar,
  but it cannot detect a dishonest description — if the nodes are VMs, say VMs, and do not
  write the word "physical".

RULES SPECIFIC TO THIS WORKER:
- kind is for smoke-testing the harness only. A kind result must never be written into
  docs/benchmarks.md, cited anywhere, or described as a benchmark.
- If the hardware does not qualify, or you cannot get it, publish NOTHING: leave agents/PLAN.md §3
  marked as prediction, leave docs/benchmarks.md declaring NO_PUBLISHED_BENCHMARK with the
  reason updated to name what was actually offered, and report the absence plainly. Do not
  soften it into "approximate" or "indicative" numbers. Stopping with no numbers is a correct
  outcome here, and it does not block the release.
- If the numbers contradict agents/PLAN.md §3's predictions, update §3, add a §14 changelog line,
  and say plainly that the prediction was wrong. The credibility of this project rests on
  that table being trustworthy.
- Nothing outward-facing: no push, no tags, no publishing images or charts.
```

## W5 — Reviewer (run per PR)

```text
GOAL: review this PR against agents/PLAN.md. Report findings ranked by severity; do not rewrite
the code unless asked.

CHECK IN THIS ORDER:
1. The seven correctness rules in §0 above. A violation is a blocker, full stop.
2. Does zero-config still work? Would `kubectl apply` + a RWX PVC still succeed with no
   user input?
3. Any new privilege — a capability, hostPath, RBAC verb? Justify or reject. Cluster-wide
   RBAC additions get special scrutiny.
4. User-facing failure modes: does every error path produce an Event a human can act on?
5. Upgrade safety: could this change break volumes provisioned by the previous version?
   PV.spec.nfs is immutable — anything that changes ClusterIP allocation, path layout, or
   fsid derivation is a data-access-loss bug.
6. Any performance claim without a committed reproduction script.
7. Test coverage of the failure paths, not just the happy path.

Report each finding as: file:line, what breaks, and the concrete input or sequence that
triggers it. Skip style nits; the linter owns those.
```
