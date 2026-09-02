# Storage modes

`local-rwx` installs two StorageClasses by default:

- `local-rwx`: NFSv4.1 ReadWriteMany. `mode: shared` is the default and the only supported RWX mode in v0.3.0. `mode: dedicated` is experimental and disabled unless the controller is started with `--enable-dedicated`.
- `local-rwx-hostpath`: node-local ReadWriteOnce with `WaitForFirstConsumer`.

Data is not replicated in any mode. A node loss is a data outage and may be permanent if the local disk is lost.

## Choose one replication layer

| Workload | Replicates itself? | Needs | Recommended storage |
|---|---:|---|---|
| MongoDB replica set | yes | RWO per pod | `local-rwx-hostpath` or another local-path class |
| Redis Sentinel or Cluster | yes | RWO per pod | `local-rwx-hostpath` |
| Postgres with streaming replication / CloudNativePG | yes | RWO per pod | `local-rwx-hostpath` |
| Kafka, Elasticsearch, ClickHouse, Cassandra | yes | RWO per pod | `local-rwx-hostpath` |
| Single Postgres that must survive node loss | no | durable RWO | replicated storage such as Longhorn |
| Nextcloud or WordPress uploads | n/a | RWX | `local-rwx` shared mode |
| Airflow DAGs/logs, Jenkins/GitLab shared cache | n/a | RWX | `local-rwx` shared mode |
| Shared ML datasets and model weights | n/a | read-mostly RWX | `local-rwx` shared mode |
| Pipeline scratch shared by stages | n/a | RWX | `local-rwx` shared mode |

Do not run a database on an NFS-backed class. MongoDB WiredTiger does not support remote filesystems. PostgreSQL and SQLite rely on `fsync` and locking semantics that are hazardous over NFS; a stalled server can produce hung I/O or a wedged database instead of a clean failure. A known database label on an NFS PVC produces a `DatabaseOnNFS` Warning Event, but provisioning continues because the label is only a heuristic.

## `shared`

One NFS-Ganesha server runs on each data node and exports one stable filesystem. Every PVC gets an isolated subdirectory. This minimizes server pods and is the zero-config default.

The controller removes an idle shared server only after its last PV is gone and `--shared-server-gc-grace` has elapsed (default `10m`). It checks every `--shared-server-gc-interval` (default `1m`). Deleting a server while any PV still references it is forbidden.

## `dedicated` (experimental, disabled by default)

Dedicated mode is **not part of the supported v0.3.0 surface**. The controller rejects a `mode: dedicated` StorageClass with a `ModeNotEnabled` Warning Event unless it is started with `--enable-dedicated` (Helm `controller.enableDedicated: true`). Its acceptance suite does not gate a release, and no isolation property is claimed for it.

Each PVC gets its own Deployment, ClusterIP Service, PDB, and NetworkPolicy. The policy allows NFS traffic from node InternalIPs and Node pod CIDRs because legitimate kubelet mount sources differ by dataplane. This is exposure reduction, not portable pod authorization: arbitrary pods can share an allowed source identity after Service NAT, while another placement can block a legitimate cross-node mount. Both failure modes were observed live on Kubernetes 1.35 with Calico v3.31.6 — an outsider reaching the ClusterIP continuously, and an authorized consumer failing to mount — so a green result on one topology is not a guarantee on another. Dedicated resources are deleted with their PVC/PV lifecycle.

Enable it only for a separate server failure domain and export, never as a security boundary. Portable per-volume authorization needs an authenticated path (for example Kerberos-backed exports) or an explicitly CNI-specific pre-DNAT backend with its own conformance matrix; neither exists yet.

Turning the flag back off never strands data: existing dedicated PVs are still deleted and their endpoints cleaned up. Only new provisioning is refused.

Example StorageClass (requires `--enable-dedicated`):

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: local-rwx-dedicated
provisioner: local-rwx.p10node.io/provisioner
parameters:
  mode: dedicated
  path: /var/lib/local-rwx
  minFreeBytes: 1Gi
  dirMode: "0777"
mountOptions: [nfsvers=4.1, hard, noatime, nodiratime]
reclaimPolicy: Delete
volumeBindingMode: Immediate
```

## `hostpath`

`local-rwx-hostpath` is RWO and `WaitForFirstConsumer`. Kubernetes schedules the consumer first; the provisioner honors `volume.kubernetes.io/selected-node`, creates the directory there, and writes matching PV node affinity. Scheduler-selected tainted nodes are accepted because the consumer already proved it tolerates that node.

Use one `volumeClaimTemplate` per database replica. Do not share one hostpath PVC between replicas.

## Mount options and free-space floor

NFS mount options are copied from the StorageClass into the immutable PV when it is provisioned. Changing a StorageClass does not mutate existing PVs. An empty list falls back to:

`nfsvers=4.1,hard,noatime,nodiratime`

Custom lists must explicitly retain NFSv4.1, hard-failure semantics, and TCP. `soft`, `softerr`, NFSv3/other minor versions, missing `hard`, and UDP are rejected with an actionable `UnsafeMountOptions` Event before an endpoint or immutable PV is created. `nconnect=4` is an opt-in for operators who have verified support on every eligible client kernel (Linux 5.3 or a suitable distro backport); it is not a zero-config default because Kubernetes cannot safely fall back after PV creation.

The node agent atomically reports `local-rwx.p10node.io/free-bytes`, `free-bytes-path`, and `free-bytes-observed-at` as annotations on a Lease named after its node in the `local-rwx-server` namespace (`kubectl -n local-rwx-server get lease <node>`). It does not write Node objects: Kubernetes RBAC cannot restrict a Node write to the writing pod's own Node, so a Node-writing agent would need cluster-wide permission to taint, label, and cordon every Node. Provisioning fails closed unless the report is no more than two minutes old, names the exact StorageClass backing path, and has at least `minFreeBytes` (default `1Gi`). A custom StorageClass `path` must come from Helm `storageClass.path`, which is also what the chart passes to the agent's `--agent-storage-path` and host mount; editing the StorageClass alone would leave the agent measuring a different filesystem and every provision failing closed. Set a Kubernetes quantity such as `10Gi`; use `0` only if intentionally disabling the entire telemetry/floor check.

## Ownership, permissions, and `fsGroup`

`dirMode` defaults to `0777`. Optional decimal `uid` and `gid` StorageClass parameters set the backing directory owner at creation time. These values are fixed for a PV.

Kubelet cannot reliably apply recursive `fsGroup` ownership changes through this NFS export, especially with root squashing. Treat `fsGroup` as an application-level mount identity hint, not a directory-provisioning mechanism. For deterministic ownership, use `uid`/`gid`, or initialize permissions from a trusted workload identity that is permitted by the export.

## Effective privileges

- Controller: non-root pod security context, RuntimeDefault seccomp, drops all Linux capabilities, no hostPath.
- Node agent: non-privileged, no privilege escalation, RuntimeDefault seccomp, drops all capabilities. It mounts only what preflight reads, all read-only: `/usr`, `/sbin`, and `/bin` to locate the `mount.nfs` helper, `/proc` to confirm NFSv4 kernel support, and the StorageClass backing path to measure free space. It does not mount host `/`, so it cannot read `/var/lib/kubelet` (which holds every Secret mounted on the node), `/etc/kubernetes`, or `/root`. Its API access is read-only on Nodes plus write access to its own namespace's free-space Leases.
- NFS server: `privileged: false`, `allowPrivilegeEscalation: false`, RuntimeDefault seccomp, and no `CAP_SYS_ADMIN`. It requests the OCI/containerd default bounding baseline plus `DAC_READ_SEARCH` and `SYS_RESOURCE` (`CapBnd=00000000a90425ff`). After initialization Ganesha drops `SYS_RESOURCE`, leaving `CapEff=00000000a80425ff`; the e2e suite checks both masks. `SETGID` from the baseline is required by Ganesha's `set_threadgroups` path; M0 proved that blindly dropping all defaults breaks the VFS FSAL. A non-containerd runtime can define a different baseline, so verify `/proc/1/status` there rather than copying these masks. hostPath is required for data and recovery state.

The server namespace therefore has a Pod Security `privileged` exemption, but the container itself is not privileged.
