# W0 NFS-Ganesha data-path spike

Date: 2026-09-01. Host: macOS arm64, Docker Desktop 29.7.2. Cluster: kind v0.33.0 with one control-plane and two workers (`kindest/node:v1.37.0`). These are **kind-only spike results**, not real-hardware benchmark results.

## Verdict

**CHANGE THE PLAN before M1; proceed with the NFS data path after both corrections below.**

The core path is validated: two nodes mounted one NFSv4.1 PVC through a Service ClusterIP, cross-node locking worked, a stable persisted shared-export FSID avoided `ESTALE` through two kinds of server restart, and data persisted on the server node's hostPath.

Two plan assumptions required correction.

First, the plan's Pod Security statement is impossible as written. Kubernetes Pod Security `baseline` rejects both:

1. the required `hostPath` volume; and
2. the required added capabilities `DAC_READ_SEARCH` and `SYS_RESOURCE`.

The harness reproduces that rejection, then changes only the spike namespace's **PSS enforcement label** to `privileged` so the non-privileged server pod can run. The pod still has `privileged: false`, `allowPrivilegeEscalation: false`, `RuntimeDefault` seccomp, and only the two explicitly added capabilities beyond the runtime defaults.

Recommended plan change: dedicate a namespace to server pods and either exempt it from Pod Security Admission or label it `pod-security.kubernetes.io/enforce=privileged`; continue enforcing the pod security context above and add policy-engine rules if cluster-level admission must constrain it. Do not claim that the namespace is PSS `baseline` compatible.

Second, shared mode has one export for many PVs, so that export's identity cannot be derived
from any individual PV UID. Doing so would make the first PVC load-bearing and could change
file handles when another PVC is used to reconstruct the server. The corrected design is:

- `shared`: generate one export FSID per server, persist it on the backing hostPath beside
  recovery state, and reuse it across pod and Deployment recreation; PV UIDs identify only
  subdirectories;
- `dedicated`: continue deriving the one export's FSID from its PV UID.

## Artifact

- NFS-Ganesha package and VFS FSAL are pinned to Debian package version `4.3-2`.
- The Debian base is pinned by digest.
- Local arm64 image size reported by Docker: `46466206` bytes.
- A local, unpublished multi-platform OCI build contained:

```text
linux/amd64 sha256:4febf569100a88801bdf108dbe856d9fc5876184dbf4b171ea8662e540a26c16
linux/arm64 sha256:29ae43bf617ea3f3932f05d512341a863f4ea44165d562f7f093095aeffed05c
```

No image was pushed or published.

Runtime inspection found one TCP listener on hexadecimal port `0801` (2049) and no UDP 2049 listener. The rendered config had `Protocols = 4`, `Minor_Versions = 1`, and `Enable_UDP = false`.

## Required checks

The complete passing run was:

```sh
./hack/spike/run.sh
```

Relevant raw output:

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

Criterion details:

- **RWX cross-node I/O:** consumer A ran on `local-rwx-spike-worker`; consumer B ran on `local-rwx-spike-worker2`. A wrote `rwx.txt`, and B read the exact run-scoped value.
- **Locking:** A's command held an exclusive `flock` for eight seconds. B's exclusive lock call blocked until release and saw the post-release marker; the measured end-to-end `kubectl exec` wall time was seven seconds in the recorded run.
- **Pod kill:** consumer Pod UIDs and restart counts were captured before and after deleting the Ganesha pod. Both remained unchanged at restart count zero. Reads and writes succeeded on the existing mounts, and the consumers' logs and command output contained neither `ESTALE` nor `stale file handle`.
- **ClusterIP vs DNS:** both kubelet mounts through `10.96.168.214` succeeded. `getent hosts local-rwx-server.local-rwx-spike.svc.cluster.local` in the kind worker's host namespace exited `2`; the DNS-backed probe pod remained `Pending`.
- **Deployment recreation:** the finalizer first held deletion. The harness explicitly removed it to model controller-authorized finalization, recreated the Deployment with the persisted shared-export FSID, and verified data while the Service UID and ClusterIP stayed unchanged.
- **Service protection:** an attempted Service deletion remained held by its finalizer, with the load-bearing Service UID and ClusterIP unchanged.
- **Recovery state:** after the restarts, host inspection showed client records below `/var/lib/local-rwx/.local-rwx/ganesha-recov/v4recov/` for both NFSv4.1 clients.

## Measurements

Method: fio 3.39, 4 KiB random I/O, `iodepth=1`, direct I/O, 64 MiB file, 15-second time-based run. Percentiles are completion latency in nanoseconds. Cache dropping was not attempted in Docker Desktop kind, so these numbers are only a reproducible development-environment observation.

Ganesha RSS, read from `/proc/1/status` in the server container:

```text
GANESHA_IDLE_RSS=8264 kB
GANESHA_4K_LOAD_RSS=8440 kB
```

fio raw percentiles:

| path / placement             | operation | p50 ns |  p95 ns |  p99 ns |
|------------------------------|----------:|-------:|--------:|--------:|
| NFS, data node               |  randread | 111104 |  154624 |  197632 |
| NFS, data node               | randwrite | 634880 | 1990656 | 2408448 |
| NFS, remote node             |  randread | 123392 |  189440 |  325632 |
| NFS, remote node             | randwrite | 342016 | 1531904 | 2179072 |
| plain hostPath, data node    |  randread |  42752 |   62720 |   91648 |
| plain hostPath, data node    | randwrite |  45312 |   74240 |  112128 |
| plain hostPath, other worker |  randread |  50944 |   87552 |  132096 |
| plain hostPath, other worker | randwrite |  45312 |   78336 |  118272 |

The two hostPath rows use each kind worker's own local path. They are a per-node ceiling comparison, not a shared-volume test.

## Exact additional verification commands

```sh
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  --output type=oci,dest=/tmp/local-rwx-server-spike.oci \
  build/server

P=$(kubectl --context kind-local-rwx-spike -n local-rwx-spike \
  get pod -l app.kubernetes.io/name=local-rwx-server \
  -o jsonpath='{.items[0].metadata.name}')
kubectl --context kind-local-rwx-spike -n local-rwx-spike exec "$P" -- \
  sh -c 'grep -E "(:0801 )" /proc/net/tcp /proc/net/tcp6; grep -E "(:0801 )" /proc/net/udp /proc/net/udp6 || true'

docker exec local-rwx-spike-worker sh -c \
  'find /var/lib/local-rwx/.local-rwx/ganesha-recov -maxdepth 3 -print | sort'
```

The multi-platform build completed successfully. The socket probe printed TCP entries and no UDP entry. The recovery probe printed `v4recov` state and records naming both NFSv4.1 clients.

## Observations and limitations

- The Debian Ganesha build logs failed optional D-Bus, Kerberos credential, and rpcbind registration attempts. NFSv4.1 serving continued and all data-path gates passed without D-Bus, Kerberos, or rpcbind processes or Services. Follow-up image work should suppress or remove these unused integrations so critical-looking startup logs do not confuse operators.
- A first strict-capability attempt dropped all runtime-default capabilities and Ganesha crashed on root-squashed I/O because its VFS FSAL calls `set_threadgroups`. The final manifest retains container-runtime defaults and adds the two planned capabilities. M1 should test and document the complete effective capability set rather than describing the two additions as the only capabilities.
- Hard NFS mounts can delay kind teardown if the NFS server disappears first. The harness deletes consumer Deployments before deleting a pre-existing cluster so clients unmount while the server is still available.
- Shared mode generates one random server-export identity, reduces it into Ganesha's valid export-ID range `1..65534`, and persists it at `.local-rwx/shared-export-fsid`. Both `Export_Id` and `Filesystem_id` use that stable value. Dedicated mode will derive its per-PV export identity from the PV UID in M2.
