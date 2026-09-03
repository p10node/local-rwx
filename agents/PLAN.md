# local-rwx — Plan

> RWX volumes for Kubernetes. Simpler than Longhorn, one step past local-path.

## 1. Positioning

The one-line version:

```
local-path : data on 1 node  ->  ReadWriteOnce   (pods must land on that node)
local-rwx  : data on 1 node  ->  ReadWriteMany   (pods anywhere, served over NFS)
longhorn   : data on N nodes ->  ReadWriteMany   (replicated, survives node loss)
```

The jump from local-path to local-rwx is *access*, not *replication*. The jump from
local-rwx to Longhorn is *replication*. Anyone who needs the second jump should use
Longhorn — this project will not pretend to cover it.

|                  | local-path-provisioner | **local-rwx**                 | Longhorn                      |
|------------------|------------------------|-------------------------------|-------------------------------|
| Data lives on    | 1 node                 | **1 node**                    | N nodes (replicas)            |
| Consumers on     | 1 node                 | **any node**                  | any node                      |
| Data path        | hostPath               | local disk + NFSv4            | distributed block + replicas  |
| Access modes     | RWO                    | **RWX / RWO**                 | RWX (via share-manager) / RWO |
| HA / replication | no                     | no (phase 2: async mirror)    | yes (sync replicas)           |
| Components       | 1 DaemonSet            | 1 controller + N server pods  | 10+ pods, engine, manager, UI |
| Install          | 1 manifest             | **1 manifest**                | Helm + prereqs                |
| Overhead         | ~0                     | low (~100–200 Mi/server, TBM) | high                          |
| Target           | dev, single node       | homelab, edge, small prod, CI | prod HA                       |

Pitch: *"I just need `ReadWriteMany` on my own disks, not a storage system."*

## 2. Prior art (checked 2026-09-01)

The idea is **not new**. Every piece exists somewhere; nothing ships it as one
batteries-included, maintained package. That gap is the reason to build.

| Project                                                                                                                                       | ★    | Status                              | What it does                                                                                               | Gap                                                                                                                                   |
|-----------------------------------------------------------------------------------------------------------------------------------------------|------|-------------------------------------|------------------------------------------------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------|
| [openebs-archive/dynamic-nfs-provisioner](https://github.com/openebs-archive/dynamic-nfs-provisioner)                                         | 175  | **archived** (last push 2024-05-29) | NFS server per PVC on top of a backing PVC → RWX. *Closest match to this design.*                          | Dead. Archived in the OpenEBS legacy cleanup (org consolidated on LocalPV + Mayastor), not because the design was wrong               |
| [kubernetes-sigs/nfs-ganesha-server-and-external-provisioner](https://github.com/kubernetes-sigs/nfs-ganesha-server-and-external-provisioner) | 481  | alive, **alpha** (push 2026-03-31)  | one ganesha pod + subdir provisioner                                                                       | Single static server you deploy yourself; no lifecycle, no node placement, no modes; deleting the deployment breaks every existing PV |
| [kubernetes-sigs/nfs-subdir-external-provisioner](https://github.com/kubernetes-sigs/nfs-subdir-external-provisioner)                         | 3.0k | alive                               | subdir per PVC                                                                                             | **Requires an NFS server you already run.** Doesn't create storage                                                                    |
| [kubernetes-csi/csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs)                                                             | 1.3k | alive, healthy                      | CSI for NFS, subdir provisioning                                                                           | Same: bring your own server (ships only an example server yaml)                                                                       |
| [rook/nfs](https://github.com/rook/nfs)                                                                                                       | 32   | **archived** 2023                   | NFS operator                                                                                               | Dead                                                                                                                                  |
| Longhorn RWX                                                                                                                                  | 8.0k | alive                               | share-manager pod per RWX volume — same architecture, plus replication                                     | Whole distributed storage system to get there                                                                                         |
| local-path-provisioner                                                                                                                        | 2.9k | alive                               | RWO only ([#70](https://github.com/rancher/local-path-provisioner/issues/70): RWX explicitly out of scope) | No RWX                                                                                                                                |

### Verdict

Two of the closest implementations are archived; the closest live one is alpha and
unmanaged. Nobody occupies "**`kubectl apply` one file, get a working RWX
StorageClass off local disks, no external NFS server, no distributed storage system**".

So the bet is **execution, not invention**:

1. **Zero-config install** — the others make you supply a server or a backing PVC first.
2. **Server lifecycle is the controller's job** — create, place, restart, GC. Nobody else does this outside Longhorn.
3. **Modes in one StorageClass** (`shared` / `hostpath`, plus experimental `dedicated`) — pick isolation vs pod count per workload.
4. **Maintained + honest docs** — the archived projects died from neglect and unclear scope, not from bad architecture. Being alive is the differentiator.

Non-goals, stated up front: no replication, no sync HA, no distributed FS. Those are
Longhorn, Ceph, and Mayastor, and the README should link to them by name.

## 3. Latency vs Longhorn — the shared-read case

This is the section the README lives or dies on. Pods sharing one PVC are usually
**read-heavy** (assets, models, configs, datasets, uploads), and there latency, not
throughput, is what people feel.

### The key structural fact

Longhorn serves RWX **through NFS too** — a `share-manager` pod running Ganesha per RWX
volume. So the NFS layer is *identical* on both sides. It cancels out. Every latency
difference comes from what sits **under** the NFS server:

```
local-rwx   pod -> NFS client -> [net] -> ganesha -> local FS -> NVMe
                                                     ^^^^^^^^^^^^^^^^ 1 hop

longhorn    pod -> NFS client -> [net] -> ganesha -> block dev -> engine -> replica 1 -> NVMe
RWX                                                                     +-> replica 2 -> [net] -> NVMe
                                                                        +-> replica 3 -> [net] -> NVMe
                                                     ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
                                                     userspace engine + synchronous replica fan-out
```

Longhorn's path is a strict **superset** of ours. It cannot be faster; it buys node-loss
survival with those extra hops. That is the honest trade, and the whole pitch.

### Where the gap shows up

| Scenario                                     | local-rwx            | Longhorn RWX                                        | Gap                    |
|----------------------------------------------|----------------------|-----------------------------------------------------|------------------------|
| Repeat read, NFS client page cache hit       | no network at all    | no network at all                                   | **none** — both ~µs    |
| Cold read (cache miss)                       | net RTT + local disk | net RTT + engine + possibly a *remote* replica read | moderate               |
| Small random read, cache-hostile             | 1 disk hop           | engine + replica selection                          | moderate–large         |
| **Write / fsync**                            | 1 local fsync        | fsync on **all** replicas, ack = slowest one        | **largest**            |
| Metadata (stat, readdir) on many small files | ganesha → local FS   | ganesha → FS on block dev                           | small                  |
| Node holding data dies                       | **volume down**      | volume survives                                     | Longhorn wins outright |

Takeaway to write into the README: *if your pods mostly read shared data, you are paying
Longhorn's replication latency on every cache miss and every write for a guarantee you
may not need. If you need that guarantee, use Longhorn — it is the right tool.*

### Client-side cache is the real win for shared reads

For the read-many case, most requests should never reach the server. Potential client tunables; only options with a fail-closed compatibility story ship as defaults:

- `nconnect=4..8` — operator opt-in only after every eligible kernel is verified; it is not a v0.3 zero-config default because mount options are immutable.
- `actimeo` / `acregmin|acregmax` — attribute-cache tuning remains post-v0.3; no `readMostly` parameter ships yet.
- `ro` mounts for read-only consumers — lets the client cache far more aggressively. Needs
  a second claim over data another PVC owns, so it arrives with adoption, not before it.
- `noatime`, `nodiratime` — kill pointless write traffic from readers.
- NFSv4.1+ **delegations** — server hands the client authority, repeat reads go fully local.
- Optional `fsc` + `cachefilesd` — on-disk client cache on the consumer node. Cold-read
  latency drops to local-disk after first touch. Phase 3, gated behind a param.

### Hypotheses to verify — no number ships until measured

Order-of-magnitude expectations, 4k, to be confirmed or corrected by the benchmark below.
**These are predictions, not results. Nothing here goes in the README unmeasured.**

|                                | local-rwx   | Longhorn RWX                |
|--------------------------------|-------------|-----------------------------|
| read, client cache hit         | ~1–5 µs     | ~1–5 µs (same)              |
| read, cold, same node as data  | ~100–200 µs | ~250–500 µs                 |
| read, cold, cross node (10GbE) | ~200–400 µs | ~400–800 µs                 |
| write + fsync                  | ~150–300 µs | ~600 µs–1.5 ms (3 replicas) |

Directional prior: a [public comparison](https://medium.com/@saeed.b.67/comparing-longhorn-vs-localpath-performance-in-my-kubernetes-cluster-2ace7073f534)
puts local-path at 6–8× (up to 17×) over Longhorn — but that is *hostPath* vs Longhorn,
with no NFS in the path. Our NFS hop eats part of that lead. Do not quote it as ours.

### Benchmark deliverable (M3, owner-gated post-v0.3.0)

`test/bench/` — one script, reproducible on a 3-node cluster, results in `docs/benchmarks.md`:

- **Tools**: `fio` (4k randread / randwrite / seqread, concurrency 1 and 32, `--latency_percentiles`),
  plus a small-file metadata test (`git clone` of a fixed repo, `ls -R` over 100k files).
- **Matrix**: local-path (RWO floor) · local-rwx `shared` · local-rwx `dedicated` ·
  Longhorn RWX (3 replicas) · Longhorn RWX (1 replica, isolates NFS from replication) ·
  raw hostPath (absolute ceiling).
- **Placement**: consumer on the data node *and* on a remote node — report both.
- **Report p50 / p95 / p99, never averages.** Publish the cache-hit row as ~equal, loudly —
  credibility comes from showing where we *don't* win.
- Cold-cache discipline: `echo 3 > /proc/sys/vm/drop_caches` between runs, on both sides.
- Re-run in CI on every minor release so the numbers cannot rot.

IO is buffered rather than `O_DIRECT`, because the client page cache is the thing under
test and `O_DIRECT` would erase the cache-hit row this section is built around. Buffered IO
makes an async queue depth meaningless, so concurrency is parallel jobs (`--numjobs`), not
`--iodepth`. The number of concurrent readers is preserved; the mechanism is not.

## 4. Who this is for — replicate at exactly one layer

> **Replication belongs at one layer, not two.** If the app already replicates, paying a
> storage system to replicate underneath is double the disk, double the write latency,
> and zero extra availability.

A MongoDB replica set with 3 members already keeps 3 copies and already fails over on its
own. Put it on Longhorn with 3 replicas and you now store **9 copies**, and every write
waits for a synchronous storage fan-out to protect data the database was already
protecting. The database's own election is faster and smarter than the storage layer's
failover, because it understands the data.

### But: these workloads want RWO, not RWX

Important nuance, and the README must not fudge it. Mongo, Redis, Postgres, Kafka do
**not** share a PVC — each pod gets its own via `volumeClaimTemplates`. So the piece of
this project they need is `mode: hostpath` (node-local RWO), not the NFS path.

| Workload                                             | Replicates itself? | Needs                | Right choice                                     |
|------------------------------------------------------|--------------------|----------------------|--------------------------------------------------|
| MongoDB replica set                                  | yes                | RWO per pod          | **`local-rwx` `mode: hostpath`** (or local-path) |
| Redis Sentinel / Cluster                             | yes                | RWO per pod          | **`hostpath`**                                   |
| Postgres w/ streaming replication (CloudNativePG)    | yes                | RWO per pod          | **`hostpath`**                                   |
| Kafka, Elasticsearch, ClickHouse, Cassandra          | yes                | RWO per pod          | **`hostpath`**                                   |
| Single Postgres, no replica, must survive node loss  | no                 | RWO                  | **Longhorn** — genuinely its job                 |
| Nextcloud / WordPress media, user uploads            | n/a                | **RWX**              | **`local-rwx` `shared`**                         |
| Airflow DAGs + logs, Jenkins/GitLab shared cache     | n/a                | **RWX**              | **`shared`**                                     |
| ML datasets / model weights read by N inference pods | n/a                | **RWX**, read-mostly | **`shared`** + `readMostly` (§3)                 |
| Shared scratch between pipeline stages               | n/a                | **RWX**              | **`shared`**                                     |

### Do not run a database on the NFS-backed class

Real data-integrity risk, not a style preference. MongoDB's WiredTiger is not supported on
remote filesystems; Postgres and SQLite have well-known `fsync` and file-locking hazards
over NFS. A stalled NFS server turns into hung I/O and a corrupt or wedged database, not a
clean error.

Actions:

- Docs say it in bold, with the `hostpath` alternative next to it.
- The controller emits a Warning Event when a PVC requesting the NFS-backed class carries
  a known-DB label (`app.kubernetes.io/name in (mongodb, redis, postgresql, mysql, ...)`).
  A hint, never a block — heuristics must not refuse valid workloads.

### Consequence for the plan

`mode: hostpath` is not a footnote — it is half the audience, and it is what makes
"one StorageClass family for the whole cluster" true. **Move it from M3 to M2.** One
install, one project: RWO node-local for apps that replicate themselves, RWX over NFS for
data that is genuinely shared.

### Non-goals — say these out loud, they are half the design

Not accidental omissions. Each one is a deliberate refusal that keeps the project small,
and each has a named better tool:

- **No synchronous replication, no storage-level HA.** Data lives on one node. → Longhorn,
  Ceph, Mayastor.
- **No distributed filesystem.** No striping across nodes, no scale-out namespace. → CephFS.
- **No Kerberos, no real tenant authentication.** `sec=sys` only. → a storage system with
  authentication if the cluster is hostile.
- **No CRDs in v0.x.** StorageClass parameters, PVC annotations and node labels are the
  whole API. This is what keeps install to one manifest, and it means nothing to upgrade,
  convert, or leave behind on uninstall.
- **No block volumes**, no `volumeMode: Block`. Filesystem only.
- **No windows nodes**, no non-Linux clients.
- **Not a backup system.** M4 adds export-to-S3; it will never be a retention policy engine.

## 5. Core design

```
PVC (RWX) ──> controller ──> mkdir /var/lib/local-rwx/pvc-<uid> on storage node
                        └──> ensure NFS server (ganesha) exporting that path
                        └──> create PV { nfs: { server: <svc ClusterIP>, path: /export/pvc-<uid> } }
Pod A (node1) ─┐
Pod B (node2) ─┴─> mount.nfs -> Service -> ganesha pod -> hostPath -> local disk
```

- **NFS-Ganesha (userspace)**, not kernel `nfsd` → no host kernel modules, many servers per
  cluster, and it can run in a non-privileged pod. It needs a `hostPath` plus
  `CAP_DAC_READ_SEARCH` (serve files owned by many UIDs) and `CAP_SYS_RESOURCE` (raise
  `nofile`). Kubernetes Pod Security **`baseline` rejects both the hostPath and those
  capability additions** (reproduced by the M0 spike), so server pods require a dedicated
  namespace labeled `pod-security.kubernetes.io/enforce=privileged` or an equivalent PSA
  exemption. This is an admission-policy level, not `privileged: true`: the container still
  ships with `privileged: false`, `allowPrivilegeEscalation: false`, RuntimeDefault seccomp,
  and only the required capability additions. Ship the dedicated namespace and document
  the distinction plainly.
- **NFSv4.1 only.** No v3 → only **one port, 2049/TCP**. No rpcbind, no statd, no mountd,
  no NLM; locking is in-protocol. (The sigs provisioner exposes *12* ports for v3 compat —
  dropping v3 is a real simplicity win and makes the Service and any firewall trivial.)
- Node only needs the **NFS client** (`nfs-common` / `nfs-utils`); preflight DaemonSet checks
  `mount.nfs` and emits a clear Event if missing.
- MVP uses the **in-tree `nfs` PV source** → no CSI driver needed → ship in days, not weeks.
  CSI comes in M4 (resize, snapshots, richer metrics).

### Correctness constraints — get these wrong and volumes break in production

These are the details that decide whether the project is trustworthy. They belong in M1,
not in a later polish milestone.

1. **The PV must hold the Service `ClusterIP`, never a DNS name.** kubelet mounts NFS from
   the **host** network namespace, using the host's `/etc/resolv.conf` — which normally
   cannot resolve `*.svc.cluster.local`. A DNS name here works on the developer's cluster
   and fails on the user's. ClusterIP is reachable from host netns via kube-proxy /
   Cilium host routing; add that to the compatibility matrix (§ M3) rather than assuming.
2. **`PV.spec.nfs` is immutable, so the Service becomes load-bearing state.** If the Service
   is deleted and recreated it gets a new ClusterIP and *every existing PV silently points
   at nothing*. This is exactly the failure the sigs provisioner is criticised for.
   Mitigation: a finalizer on the Service and the server Deployment, the allocated
   ClusterIP recorded in a PV annotation, and a documented `--recover` path that recreates
   the Service pinned to the same `spec.clusterIP`.
3. **Pin a stable `fsid` per export.** Ganesha generates file handles from it; if it changes
   on restart or reschedule, live clients get `ESTALE` and pods must be restarted.
   `dedicated` mode has one export per PV, so derive that FSID from the deterministic
   external-provisioner PV name (`pvc-<PVC UID>`). The PV object's own UID does not exist
   until after the provisioner returns the PV object and therefore cannot seed the export.
   `shared`
   mode has one export for many PVs, so it must never derive the export identity from any
   individual PV: generate the server export FSID once, persist it on the backing hostPath
   beside recovery state, and reuse it across pod/Deployment reconstruction. PVC UIDs identify
   shared-mode subdirectories, not the shared export. A stable FSID makes a server restart a
   pause, not an outage.
4. **Persist Ganesha's NFSv4 recovery state** on the same hostPath (`.local-rwx/ganesha-recov/`).
   Without it the grace period cannot reclaim locks after a restart, and clients that held
   locks lose them.
5. **`shared` mode uses one export + subdir paths, not one export per PVC.** The NFSv4
   pseudo-filesystem lets each PV mount `/export/pvc-<uid>` from a single export, so
   provisioning a PVC is `mkdir` plus a PV object — **no Ganesha reconfiguration, no
   reload, no restart, nothing to break on the hot path**. The cost is that exports are not
   isolated from each other; `dedicated` mode exists for when that matters (§ Security).
6. **The server pod is pinned to the node holding the data** (`nodeAffinity` on the chosen
   node) and gets a `PodDisruptionBudget` + `system-cluster-critical` priorityClass.
   Draining that node stops the volume — document it plainly; do not let a drain surprise
   anyone.
7. **NetworkPolicy does not provide a portable consumer identity for in-tree NFS.** Mount
   traffic originates in host netns, while Service NAT and CNI policy ordering can expose a node
   IP, pod-CIDR address, or another intermediate source to the server. Allowing the legitimate
   source can also allow arbitrary pod TCP; restrictive peers can instead block legitimate
   cross-node mounts. Treat any shipped policy as exposure reduction until an authenticated or
   explicitly CNI-specific pre-DNAT design passes its full conformance matrix.

### Server modes (StorageClass param `mode`)

- `shared` (default) — one ganesha Deployment per storage node, one export, subdir per PVC. Fewest pods, no reconfiguration on provision.
- `dedicated` — one ganesha Deployment + Service per PVC. Isolation, independent restart, per-volume tuning.
- `hostpath` — no NFS, plain node-local PV with node affinity (drop-in local-path replacement for RWO).

### Mount options — fixed explicitly at provisioning

The StorageClass ships explicit `mountOptions`, because the kernel's implicit choices are
not the ones we want:

- `nfsvers=4.1` — pin it. The server is v4.1-only; letting the client negotiate leaves a
  confusing failure when it tries something else.
- `hard` — **never `soft`.** A soft mount turns a slow or restarting server into silent I/O
  errors and corrupt files. `hard` makes it a pause instead, which is exactly what the
  stable-fsid work in §5.3 buys us. Non-negotiable for a filesystem holding real data.
- `noatime`, `nodiratime` — readers should not generate write traffic.
- `nconnect=4` (kernel ≥ 5.3, including some distro backports) — an explicit opt-in after
  the operator verifies every eligible client. It is not in the zero-config class because
  a portable preflight cannot infer all backports, Kubernetes does not retry a rejected
  mount option, and `PV.spec.mountOptions` cannot be changed after provisioning. There is
  no honest silent fallback once a PV exists.
- `readMostly: "true"` StorageClass param → a generous `actimeo`, the §3 shared-read lever.

**`PV.spec.mountOptions` is fixed at provision time.** Changing the StorageClass later does
not touch existing PVs. Document that, and treat the defaults as a decision that is
expensive to revisit, not a tunable.

**`hard` has an operational consequence**: if the server is gone, clients block forever.
So the uninstall and drain order is *consumers first, server second*. The M0 spike hit this
in teardown. It belongs in the runbook (§13), and `local-rwx uninstall` should enforce it.

### Volume binding mode — differs per mode, and getting it wrong breaks scheduling

- `shared` / `dedicated` → `Immediate`. Any node can mount over the network, so there is
  nothing to wait for. (This is what ships today.)
- `hostpath` → **must be `WaitForFirstConsumer`.** The data is reachable from exactly one
  node, so the volume cannot be bound before the scheduler has placed the pod. Binding
  immediately would pin the volume to a node the pod may never be scheduled to, and the pod
  hangs unschedulable. This is why W3 needs a **second StorageClass**, not just a parameter.

### Ownership and permissions

The most common support question every hostPath/NFS provisioner gets. Decide it, do not
leave it to chance:

- Backing directories are created `0777` by default, which works with `rootSquash` on for
  the overwhelming majority of workloads.
- StorageClass params `dirMode`, `uid`, `gid` for the rest.
- Document how this interacts with pod `fsGroup` — over NFS, `fsGroup` does not recursively
  chown the way it does for block volumes, and users will hit that.
- `rootSquash: "false"` stays available and stays documented as a cross-tenant escalation
  vector (§ Security).

### Server pod lifecycle

- **Deployment strategy `Recreate`**, never RollingUpdate: two Ganesha pods must not hold the
  same hostPath and port. Shipped.
- **A readiness probe on 2049/TCP is required.** Without one the pod joins the Service the
  moment the container starts, before Ganesha has bound the port, so mounts in that window
  fail. **Not shipped today — M2 must add it.** No liveness probe: restarting a busy NFS
  server on a probe timeout turns a slow moment into an outage.
- **Resource requests are required.** The server pod currently has none, which makes it
  BestEffort — *the first thing the kubelet evicts under node memory pressure*, taking every
  volume on that node with it. **Not shipped today — M2 must add it**: requests sized from
  the measured RSS, and a generous limit or none, because an OOMKill here is an outage.
- **Idle server GC**: a shared server stays as long as any PV references its node, protected
  by the finalizer. When the last one is deleted, remove the Deployment, Service and PDB
  after a grace period (default 10m, configurable) so churn does not thrash them.
- **Upgrading the server image is a pause, not an outage** — stable fsid plus persisted
  recovery state make it so. Test that explicitly on every release, the same way M1 tests
  restart.

### Storage node selection

- Label: `local-rwx.p10node.io/storage=true`. No label anywhere → every node eligible.
- `nodeName` StorageClass param, or annotation `local-rwx.p10node.io/node` on the PVC, pins explicitly.
- Otherwise: pick least-used labeled node (by count of volumes + free space reported by the node agent).

### Capacity

- MVP: dir only, request size is advisory (documented honestly, like local-path).
- Opt-in `backing: loop` — sparse image file sized to the request, `mkfs.ext4`, mounted,
  exported → real enforcement + resize by growing the file.
- Opt-in `backing: xfsquota` — XFS project quota on the subdir, no loop overhead.
- **Both cost privileges**: mounting a loop device or setting a project quota needs
  `CAP_SYS_ADMIN` on the agent. That is why capacity enforcement is opt-in and off by
  default — the zero-config path must stay unprivileged.

### Reclaim

`reclaimPolicy: Delete` → `rm -rf` or move to `archived-<ns>-<pvc>-<ts>/` when `archiveOnDelete: true` (default true — deleting data must be deliberate).

### Security & isolation — read before multi-tenant use

**NFS `sec=sys` provides no authentication.** The server trusts whatever UID the client
sends. Any workload that can reach `ClusterIP:2049` and knows an export path can mount it
and read or write another namespace's data. This is inherent to NFS without Kerberos, and
it is equally true of Longhorn RWX and every subdir provisioner — but it must be stated,
not left for a user to discover.

What we do about it:

- Paths are PVC UIDs (also embedded in the deterministic PV name), so they are not guessable,
  but that is obscurity, not a control.
- The controller creates an exact-selector NetworkPolicy per dedicated endpoint and allows 2049
  from discovered node InternalIPs and Node pod CIDRs because both source forms occur for kubelet
  mounts across dataplanes. Shared endpoints have no default policy because restrictive peers
  blocked legitimate cross-node mounts in live Calico testing. Neither state is a workload
  authorization boundary: Service
  source-NAT behavior is CNI-dependent and can make arbitrary pod traffic appear node-originated.
- `mode: dedicated` gives one server + one Service per PVC, providing an independent failure
  domain and export. It does **not** make NFS `sec=sys` safe for hostile multi-tenancy.
- `rootSquash` defaults to **on**, with backing dirs at `0777`, which covers the common
  case. `rootSquash: "false"` is available and documented as a privilege-escalation vector
  across tenants — never make it the default.
- Kerberos (`sec=krb5p`) is **out of scope**. Saying so is better than a half-implementation.

README gets one honest line: *for a trusted cluster this is fine; for hostile
multi-tenancy, you want a storage system with real authentication.*

## 6. Components

| Name                   | Kind                             | Job                                                                                  |
|------------------------|----------------------------------|--------------------------------------------------------------------------------------|
| `local-rwx-controller` | Deployment (1, leader-elected)   | watch PVC, provision/delete, manage server pods, create PV                           |
| `local-rwx-server`     | Deployment per node or per PVC   | nfs-ganesha v4.1 (:2049 only), hostPath backing dir, PDB + `system-cluster-critical` |
| `local-rwx-agent`      | DaemonSet (installed by default) | preflight (`mount.nfs`), free-space reporting                                        |

Images: `ghcr.io/p10node/local-rwx-controller`, `ghcr.io/p10node/local-rwx-server` — multi-arch `linux/amd64,linux/arm64`.

## 7. Install paths (all must work day 1)

```bash
# 1. one manifest
kubectl apply -f https://github.com/p10node/local-rwx/releases/latest/download/local-rwx.yaml

# 2. helm (OCI, no repo add)
helm install local-rwx oci://ghcr.io/p10node/charts/local-rwx -n local-rwx --create-namespace

# 3. kustomize
kustomize build github.com/p10node/local-rwx/deploy/kustomize?ref=v0.3.0 | kubectl apply -f -
```

Then:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata: { name: shared-data }
spec:
  accessModes: [ReadWriteMany]
  storageClassName: local-rwx
  resources: { requests: { storage: 10Gi } }
```

Zero required config. Defaults: `mode=shared`, path `/var/lib/local-rwx`,
`archiveOnDelete=true`, `minFreeBytes=1Gi`, hard NFSv4.1 mounts.

## 8. Repo layout

```
cmd/controller/          # controller plus the --agent DaemonSet entry point
internal/provisioner/    # PVC -> dir + PV
internal/nfs/            # ganesha deploy/svc reconcile, export config
internal/node/           # node pick, free space, affinity
build/server/            # ganesha Dockerfile + config template
deploy/manifest/         # generated all-in-one yaml
deploy/kustomize/{base,overlays}
charts/local-rwx/        # helm
test/e2e/                # kind/k3d
test/bench/              # harness ships ahead of the evidence; it refuses to publish
                         # docs/benchmarks.md until the hardware qualifies
docs/                    # README, comparison, troubleshooting, tuning
.github/workflows/       # ci, release (goreleaser + buildx + helm oci push)
```

Go, `sigs.k8s.io/sig-storage-lib-external-provisioner/v10` + `controller-runtime`.

## 9. Milestones

**M0 — Spike (1–2d)**: ganesha container exporting hostPath, 2 pods on 2 nodes writing the same file in kind. Prove data path before writing a controller.

**M1 — MVP v0.1.0 (1–2w)**: `mode=shared`, provision/delete + archive, **all seven correctness constraints from §5** (ClusterIP in PV, Service/Deployment finalizers, stable persisted shared-export fsid, persisted recovery state, single export + subdir, pinned server + PDB, NetworkPolicy example), all-in-one manifest, README with the 3-box comparison, e2e in kind incl. a server-restart test that asserts no `ESTALE`.

**M2 — v0.2.0**: `mode=dedicated`, node selection + affinity, preflight agent, **`mode=hostpath` + its own `WaitForFirstConsumer` StorageClass (§4, §5)**, explicit `mountOptions` defaults, server readiness probe + resource requests, idle-server GC, ownership params, quieter Ganesha image (drop the unused D-Bus/Kerberos/rpcbind noise) and documented effective capability set, Helm chart, kustomize, multi-arch release, metrics (`/metrics`: volumes, bytes, mount errors).

**M3 — v0.3.0**: shared/hostpath modes, packaging and upgrade gates, node preflight,
free-space provisioning floor, tuning/mode docs, and a Kubernetes n-2 kind matrix. Real-hardware
benchmarks (§3), quota-backed capacity enforcement (`loop` / `xfsquota`), resize, and the full
distro/CNI matrix remain blocked post-v0.3; no benchmark number ships until the required hardware exists.

**M4 — v0.4.0**: CSI driver (keeps in-tree path working), snapshot/backup to S3 via restic or kopia.

**M5 — v0.5.0**: async mirror to a second node (periodic rsync/dm), fast manual failover. Explicitly *not* synchronous HA — that's Longhorn's job, and saying so is a feature.

## 10. Risks / decisions

The v0.3 disposition of every item below — concrete mitigation and what remains open — is
maintained item by item in `docs/risks.md`.

- **NFS client missing on nodes** → mounts hang with an opaque error. Mitigation: preflight agent + Event + big README section. Highest support-load risk.
- **Single point of failure per volume** — by design. Say it loudly on the README; do not let anyone deploy it thinking it is HA.
- **Service deletion breaks every PV pointing at its ClusterIP** — finalizers + documented
  recovery (§5.2). The single most likely way a user loses access to their data.
- **Pod Security `baseline` and `restricted` reject the server** because both disallow its
  `hostPath`, and neither permits the two required capability additions. Ship a dedicated
  namespace with PSS `privileged` enforcement while keeping the server container explicitly
  non-privileged and narrowly constrained; document this as the first troubleshooting entry.
- **NFS without Kerberos has no authentication** — a trusted-cluster tool by construction.
  Never let the README imply tenant isolation it does not have.
- **Ganesha image size / stability** — pin a version, run a soak test in CI. Fallback: `nfsd` in a privileged pod behind a build flag.
- **Node drain = volume outage** for every consumer of that node's server. Inherent to
  "data on 1 node"; document, and make M5's mirror + manual failover the answer.
- **In-tree NFS plugin deprecation** — no removal announced, but M4 CSI is the hedge.
- **Same-node traffic still crosses the network stack** — no hostPath shortcut exists once a PV is NFS. Measure it (§3) and publish the number rather than implying hostPath speed.
- **Thin differentiation** — a competent team could fold `shared` mode into the sigs ganesha
  provisioner. Defence is polish + maintenance speed + docs, so treat release cadence and
  issue response as features, not chores.
- **Name**: settled. `local-rwx`, confirmed 2026-09-03 (§14). It was already the name in code, so the risk closed without a migration; renaming a StorageClass or an image path after release would have been expensive.

## 11. Docs (ship with v0.1.0)

- README: 3-box diagram, 60-second quickstart, honest "when NOT to use this".
- `docs/comparison.md` — the §2 prior-art table, kept honest and up to date. Link Longhorn/Ceph/Mayastor for the replication case instead of hand-waving.
- `docs/troubleshooting.md` — mount hangs (missing client), `ESTALE`, PSA rejection,
  ClusterIP unreachable from host, node drain behaviour.
- `docs/security.md` — the `sec=sys` reality, NetworkPolicy examples, when to use `dedicated`.
- `docs/runbook.md` and `docs/migration.md` — see §13.
- `docs/benchmarks.md` — created only when §3 numbers are measured on real multi-node hardware,
  together with the reproduction script. kind results are not publishable benchmarks.

## 12. Compatibility and support policy

§2 concluded the differentiator is *being maintained*. That is a promise, and an unkept one
is worse than never making it. So write the promise down and keep it small enough to hold:

- **Kubernetes n-2**, tested in CI against each supported minor. State the minimum in the
  README and fail install cleanly below it, rather than failing mysteriously at provision.
- **Distros in the matrix**: kind (CI), k3s, RKE2, Talos, kubeadm, EKS-on-metal.
  For each, verify NFS client presence *and* ClusterIP reachability from the host netns —
  the two things §5.1 depends on.
- **CNI matrix**: kube-proxy iptables, IPVS, and Cilium with kube-proxy replacement. Cilium
  is the one most likely to break host-netns ClusterIP access; test it, do not assume.
- **SemVer, and `PV.spec.nfs` compatibility is the hard boundary.** Any change to ClusterIP
  allocation, path layout, or fsid derivation is a breaking change even if the Go API is
  untouched, because it can strand existing volumes.
- **Upgrade testing is a release gate**, every release: install N-1, provision, upgrade,
  assert the volume is still mounted and writable.
- **Support commitments**: triage new issues within a week, security reports within 48h,
  a release at least quarterly even if it only bumps dependencies. If these cannot be met,
  lower them in the README rather than quietly missing them.
- **Apache-2.0, DCO** (not a CLA), CONTRIBUTING and a code of conduct from day one.

## 13. Operations: runbook and migration

`docs/runbook.md` — each entry needs the exact commands, tested:

- **Storage node permanently dead.** The data is on its disk. Recovery is physical: move the
  disk or restore a copy onto a replacement node, label it, then re-point the volume. Write
  the honest version — for some users the answer is "restore from backup", and they need to
  know that *before* the node dies, not after.
- **Node drain.** Draining the server's node stops every volume it serves. Cordon, move
  consumers, then drain. Explain what a hard mount does while it waits.
- **Disk full.** Without capacity enforcement (default), one PVC can consume the node's
  disk and take down every other volume on it — plus the kubelet. Ship a free-space metric
  and an alerting rule, and refuse to provision below a floor.
- **Server OOMKilled / evicted.** Symptoms, why requests matter (§5), how to recover.
- **`ESTALE` after a restart.** Should be impossible by design; if it happens the fsid or
  recovery state is wrong. Say what to collect before restarting anything.
- **Uninstall.** Consumers first, then servers, then the controller. Reverse order leaves
  hung mounts that survive a reboot.

`docs/migration.md`:

- **From local-path-provisioner** → `hostpath` mode. Same shape, so this should be a
  documented PV-adoption procedure, not a data copy.
- **From nfs-subdir-external-provisioner / the archived OpenEBS provisioner** → adopt an
  existing directory tree instead of copying terabytes. An `--adopt` path that creates PVs
  over existing data is worth building; it is the cheapest way to win their users.
- **To Longhorn**, when someone outgrows us. Documenting the exit honestly is a trust
  signal, and it costs nothing.

## 14. Plan changelog

Reality corrects the plan; the plan does not get to be wrong quietly.

- **2026-09-01, M0** — Pod Security: the plan claimed `baseline` sufficed. The spike proved
  `baseline` rejects **both** the hostPath and the two capability additions. Server pods need
  a `privileged`-enforced namespace or an exemption, while the container itself stays
  non-privileged. §5 corrected.
- **2026-09-01, M0** — fsid: the plan said "derive from PV UID". That is right for
  `dedicated` (one export per PV) and wrong for `shared` (one export for many PVs). Shared
  mode now generates one export identity and persists it on the backing hostPath. §5.3
  corrected.
- **2026-09-01, M0** — capabilities: dropping all runtime defaults breaks Ganesha's VFS FSAL
  (`set_threadgroups`). The effective set is runtime defaults plus the two additions, and M2
  owes users the exact list.
- **2026-09-01, source review** — three gaps found in the shipped M1 code and folded into
  M2: no `mountOptions` on the StorageClass, no readiness probe on the server, and no
  resource requests on the server pod (BestEffort QoS — first to be evicted, taking every
  volume on the node with it).
- **2026-09-01, M2 implementation** — dedicated fsid identity corrected from the unavailable
  post-create PV object UID to the deterministic external-provisioner PV name
  (`pvc-<PVC UID>`). The same PVC UID already names the backing directory, so retries retain
  one export identity.
- **2026-09-01, M2 implementation** — removed the proposed silent `nconnect` fallback:
  Kubernetes treats rejected mount options as mount failures and existing
  `PV.spec.mountOptions` are immutable. Support and migration docs now require deciding the
  option before provisioning.
- **2026-09-01, v0.3 scope** — a controller `--adopt` command is not implemented. The
  migration guide documents the supported static-PV adoption/copy procedures and the
  required writer quiescence and backup; automated adoption remains post-v0.3 work.
- **2026-09-02, v0.3 integration** — the node agent ships as `--agent` on the controller
  binary rather than a second `cmd/agent` binary. It is installed by default so the 1 GiB
  free-space floor can fail closed without optional hidden state. §6 and §8 corrected.
- **2026-09-02, benchmark harness ahead of evidence** — `test/bench/` now exists even though
  no numbers do. §11 previously said the directory was absent until real evidence arrived, but
  the harness is not evidence: it refuses to write `docs/benchmarks.md` unless every node shows
  a non-rotational NVMe device, steal time at or below 1%, and inter-node round trips above
  0.03ms, and unless the Longhorn rows were measured. §3's tooling line changed from "iodepth 1
  and 32" to concurrency 1 and 32: the harness measures buffered IO because the client page
  cache is what §3 is about, and an async queue depth means nothing for buffered IO, so
  concurrency is `--numjobs`. The number of concurrent readers is unchanged.
- **2026-09-02, v0.3 evidence policy** — Gate E requires real multi-node hardware; kind
  shares one host and cannot produce publishable cross-node latency. Benchmark and
  quota/resize promises moved out of the v0.3 shipped list rather than fabricating evidence.
  §3, §8, §9, and §11 corrected.
- **2026-09-02, v0.3 source review** — mount options now flow from the StorageClass into
  immutable PVs and unsafe soft mounts fail with a Warning; the node agent reports capacity
  with conflict-safe patches, explicit host `/proc`, and fail-closed errors; placement enforces
  a 1 GiB floor while preserving scheduler-selected tainted nodes. Each defect has regression
  coverage, and the optional alert rules cover low, failed, and missing reports.
- **2026-09-02, v0.3 release integration** — `charts/local-rwx/Chart.yaml` is the release
  version source for generated and Helm-default image tags. Generation rejects chart
  version/appVersion drift, and release CI rejects mismatched Git tags before publishing.
- **2026-09-02, v0.3 server image** — the pinned Debian Ganesha build unconditionally starts
  optional D-Bus, rpcbind, and callback-GSS initialization. The image now runs its already
  compiled integration attempts but filters only their exact verified failure messages; it
  does not run D-Bus/rpcbind daemons or expose port 111. A FIFO preserves Ganesha as PID 1
  and retains all other warnings. Live image smoke and Gate D inspect real startup logs.
- **2026-09-02, Gate D security evidence** — Calico v3.31.6 on three-node kind enforced the
  dedicated server policy selector, but an outsider pod could still reach the Service
  ClusterIP on TCP/2049 for more than 60 seconds because the policy must allow node-originated
  kubelet mounts and Service dataplane source rewriting can present pod traffic as node traffic.
  Dedicated mode is therefore an independent endpoint/failure domain, not a portable
  multi-tenant authorization boundary.
- **2026-09-02, dedicated mode descoped from v0.3.0** — a second Gate D run reproduced the
  opposite failure too: after moving NetworkPolicy creation ahead of the Deployment and adding
  node InternalIP and pod-CIDR peers, the *authorized* consumer failed to become Ready. Both
  failure directions are placement- and dataplane-dependent, so no portable guarantee exists.
  Rather than ship an isolation claim the architecture cannot keep, `mode: dedicated` leaves the
  supported v0.3.0 surface: the controller refuses it unless started with `--enable-dedicated`
  (Helm `controller.enableDedicated`, default `false`), the e2e suite asserts that refusal by
  default, and the isolation suite becomes opt-in and non-gating behind
  `LOCAL_RWX_E2E_DEDICATED=1`. Existing dedicated volumes are still deleted and cleaned up with
  the flag off. Gate D no longer blocks the release; a supported dedicated mode needs an
  authenticated per-volume path or an explicitly CNI-specific pre-DNAT backend with its own
  conformance matrix, and is deferred past v0.3.0.
- **2026-09-03, v0.3 source rescan** — four defects found by reading every file against this
  plan, each fixed with a regression lock. (1) Node selection broke its own free-space
  tie-break: it read `free-bytes` from the Node object, which the agent stopped writing when
  telemetry moved to a namespaced Lease, so equal-volume nodes always tied on name and an
  annotation written by anything else could steer placement. It reads the lease report now.
  (2) `internal/nfs` carried an unused Go copy of the shared-export FSID generator and the
  Ganesha config renderer; the shipped versions are in `build/server/`, the copies had already
  drifted from them, and their tests measured the copies. Deleted, with the tests retargeted at
  the files the image is built from. (3) Directory-operation Jobs pin `nodeName` but tolerated
  no taint, so a `hostpath` volume following a scheduler-selected tainted node, or any transient
  NoExecute taint, could evict the mkdir or archive a PVC operation was waiting on. (4) The
  controller Role granted `leases` twice.
- **2026-09-03, access modes corrected** — §1 claimed ROX. Dynamic provisioning always creates
  an empty directory, so a claim whose only access mode is read-only can never receive data;
  offering it would provision an unusable volume rather than deliver a feature. ROX becomes
  meaningful together with adoption of existing data, which is post-v0.3. §1 and §3 corrected.
- **2026-09-03, Gate E became a claim gate** — the candidate had made itself unreleasable:
  §9 puts real-hardware benchmarks after v0.3, while the tag workflow refused any release
  without `docs/benchmarks.md`. Those two rules cannot both hold, and the one worth keeping is
  the narrower one — a claim may never exceed its evidence. `docs/benchmarks.md` is now
  mandatory either way and declares its state: `GATE_E_STATUS: NO_PUBLISHED_BENCHMARK` plus a
  reason, with the guard verifying that no half-evidence field, no committed results file, and
  no performance figure in `README.md` or `docs/comparison.md` accompanies it; or the four
  owner-evidence fields, checked exactly as before. A release that publishes no number needs no
  benchmark; the moment one appears, the evidence path applies.
- **2026-09-03, Gate E hardware disposition** — the owner offered three hosts for measurement
  and confirmed they are virtual machines on **one** physical host. That fails both facts §3's
  argument rests on: the cross-node rows would never leave the box, and the three "one local
  fsync" write paths would contend on a single device. `test/bench/run.sh` step 0 would
  disqualify it, and describing it honestly would trip the guard's own single-host rejection, so
  no number is published. Real-hardware benchmarks stay post-v0.3, and `docs/benchmarks.md`
  records the reason rather than leaving the absence unexplained.
- **2026-09-03, `--recover` crash loop found by re-running the gate** — the lifecycle e2e was
  re-run because source had changed, and it failed at the `--recover` check with the controller
  in `CrashLoopBackOff`. Two independent defects, neither introduced by the rescan. First,
  recovery stamped the mutable `provisioning-since` lease into the server Deployment **and its
  pod template**, so every reconciliation of an existing endpoint forced a Recreate rollout — an
  outage for every consumer on that node, during the one operation whose purpose is to restore
  service. That annotation is GC bookkeeping and `GarbageCollectShared` only ever reads it from
  the Service, so the Deployment now carries immutable identity only. Second, an endpoint with
  no available replica failed the whole image-reconcile fleet, and because that runs at leader
  start the process exited: with defect one restarting the server on every attempt the loop was
  self-perpetuating, and on its own it means one dead node stops provisioning, GC and recovery
  cluster-wide. Unavailability is now a liveness condition — that endpoint is skipped, named in
  a log line, and reconciled at the next leadership acquisition — while configuration drift
  still fails the fleet before any mutation. §5's server-lifecycle section already promised that
  an image upgrade is "a pause, not an outage"; it now is one for recovery too.
- **2026-09-03, first install on real nodes** — three x86-64 KVM guests running Ubuntu 24.04.4
  under k3s 1.36.4 exposed two defects that kind structurally cannot reproduce, because the e2e
  harness installs `nfs-common` as a setup step and therefore never boots a stock node. First,
  a fresh Debian/Ubuntu node with `nfs-common` installed registers no `nfs4` in
  `/proc/filesystems` until something loads the module, and the kernel autoloads it on the first
  real mount; the preflight read that absence as "no NFSv4 support", zeroed the node's free
  bytes, and left every PVC on the cluster Pending. Zero-config install on the distro §10 tells
  people to use could provision nothing. The preflight now also accepts an `nfsv4` module
  installed for the running kernel. Second, because a failed preflight is signalled by
  publishing zero free bytes, the PVC blamed disk space on nodes with 13 GB free; the agent now
  publishes the reason on its lease and placement quotes it. §10's "highest support-load risk"
  line stands, and this is what it looks like in practice.
- **2026-09-03, the benchmark harness had never measured anything** — every `fio` JSON in every
  recorded run of `test/bench/` was zero bytes. `--latency_percentiles=1` is not a fio option;
  fio 3.39 rejects it and emits `clat_ns.percentile` by default. So Gate E had a second,
  independent blocker nobody had seen: even on qualifying hardware the harness would have
  refused to publish because every job failed. It had only ever run on hardware disqualified in
  step 0, so the failures never became the reason it stopped. §3's tooling line is unchanged;
  the harness now produces the numbers it promised.
- **2026-09-03, the harness cannot detect co-located VMs** — its inter-node round-trip floor is
  a lower bound, not a proof of separate machines. Three KVM guests on one physical host
  measured 0.47ms between each other, comfortably above the 0.03ms floor, while the rotational
  disk and 2% steal checks correctly disqualified the cluster. Nothing running inside a guest
  can see through a hypervisor's virtual network, so co-location stays an operator assertion in
  `GATE_E_HARDWARE`, which `hack/gate-e-guard.sh` rejects when it names a single host.
  `test/bench/README.md` no longer implies the round-trip check proves anything more.
- **2026-09-03, name confirmed** — the owner settled §10's open naming risk on `local-rwx`. It
  was already the name everywhere in the tree, so the decision costs nothing and changes no
  byte: module path `github.com/p10node/local-rwx`, images
  `ghcr.io/p10node/local-rwx-{controller,server}`, StorageClasses `local-rwx` and
  `local-rwx-hostpath`, API group `local-rwx.p10node.io`. From here it is a compatibility
  boundary under §12 like `PV.spec.nfs`: renaming any of those strands existing volumes and
  would be a breaking release, not a rebrand.
