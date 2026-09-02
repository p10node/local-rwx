# Comparison

| System                | Access | Data path                                  | Replication  | Node-loss behavior                   | Best fit                                           |
|-----------------------|--------|--------------------------------------------|--------------|--------------------------------------|----------------------------------------------------|
| local-path / hostPath | RWO    | pod → local filesystem                     | none         | volume unavailable                   | one pod, or applications that replicate themselves |
| local-rwx shared      | RWX    | pod → NFSv4.1 → Ganesha → local filesystem | none         | all volumes on that node unavailable | shared files with external backup/source of truth  |
| Longhorn RWX          | RWX    | pod → NFS → storage engine → replicas      | configurable | survives within replica policy       | storage-level availability                         |
| CephFS                | RWX    | pod → Ceph client → distributed filesystem | distributed  | survives within pool policy          | larger multi-node installations                    |

local-rwx removes a replicated storage engine from the hot path; it does not claim measured performance until the M3 hardware benchmark is complete. Cache hits may make systems look similar. Synchronous writes and cold reads are where their data paths differ, but no project-specific latency number is published without a reproducible hardware run.

If node-loss survival is required, use Longhorn, Ceph, Mayastor, or another replicated system. If a database already replicates each member, use node-local RWO storage rather than sharing one NFS PVC; the installed `local-rwx-hostpath` class provides this mode with `WaitForFirstConsumer`.
