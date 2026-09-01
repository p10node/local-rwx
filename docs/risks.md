# v0.3 risk status

This file answers each risk in `PLAN.md` §10. “Mitigated” means a concrete control exists; it does not mean the underlying trade-off disappeared.

| Risk | Mitigated | Still open |
|---|---|---|
| NFS client missing on nodes | The agent/preflight path detects NFSv4 client support and emits an actionable Event; runbook names distro packages. | Every supported distro/CNI row still needs release evidence. A node can drift after install. |
| Single point of failure per volume | README, modes guide, runbook, and migration guide state that data lives on one node and name Longhorn/Ceph/Mayastor when replication is required. | Inherent by design. Backup and node recovery remain operator-owned. |
| Service deletion strands immutable PVs | Service/Deployment finalizers, recorded ClusterIP annotation, fail-closed validation, and `--recover` at the exact IP are implemented and exercised by e2e. | Forced finalizer removal plus ClusterIP reuse can make recovery impossible; restore/migration is then required. |
| Pod Security rejection | Dedicated server namespace uses privileged PSA enforcement while the container remains non-privileged, RuntimeDefault-seccomp, and narrowly configured. | Clusters with stricter admission engines need an explicit exemption/policy. Runtime-default capabilities are retained because dropping all broke the tested VFS path. |
| NFS `sec=sys` has no authentication | Security docs, root squash default, node-source NetworkPolicy, and dedicated mode isolation make the trust boundary explicit. | Hostile multi-tenancy is unsupported; no Kerberos is planned. Node-originated traffic limits namespace-level attribution. |
| Ganesha image size/stability | Version/base are pinned, the image is multi-arch, optional integration noise is removed/silenced, readiness gates endpoint publication, and requests avoid BestEffort eviction. | Long-duration soak evidence and each-release image scanning remain release work. |
| Node drain outage | Server pinning/PDB/critical priority and a consumer-first drain runbook reduce accidental disruption. | Inherent until a separately designed mirror/failover milestone; a PDB cannot move local data. |
| In-tree NFS plugin deprecation | Compatibility boundary is documented and future CSI work is the planned hedge. | No CSI implementation in v0.3. Kubernetes upstream removal would require a breaking migration. |
| Same-node NFS networking overhead | Honest architecture docs and a real-hardware benchmark gate prevent unsupported claims. | Gate E remains open without a real multi-node cluster; no kind numbers may be published. |
| Thin differentiation / maintenance | Three install paths, lifecycle/recovery, modes, upgrade gate, runbook/migration, and written support targets define the maintained product. | Commitments begin only after release and require sustained human maintenance. |
| Final name | `local-rwx` is consistently used in code and is the lead recommendation. | Human confirmation is required before any public tag, image, chart, or repository publication. |
