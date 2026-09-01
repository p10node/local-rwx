# Security

## Trust model

local-rwx v0.1.0 uses NFS `sec=sys`. The server trusts numeric UID and GID values supplied by clients; it does not authenticate workloads. A workload that can reach TCP 2049 and learns another export path may impersonate file ownership. PVC UID-based paths reduce accidental discovery but are not authorization.

Use shared mode only in a trusted cluster. Kerberos is out of scope. Dedicated mode, which permits per-volume network scoping, is planned for v0.2.0.

## Pod Security

The generated manifest creates:

- `local-rwx-system` with restricted Pod Security enforcement for the controller;
- `local-rwx-server` with privileged Pod Security enforcement because Kubernetes baseline/restricted policies reject hostPath and the required capability additions.

The server container itself remains explicitly non-privileged:

- `privileged: false`;
- `allowPrivilegeEscalation: false`;
- seccomp `RuntimeDefault`;
- the container runtime's default capability set retained, with only
  `CAP_DAC_READ_SEARCH` and `CAP_SYS_RESOURCE` added explicitly;
- no `CAP_SYS_ADMIN`.

Dropping all runtime-default capabilities is not currently supported: the Debian
Ganesha VFS path needs `set_threadgroups` during root-squashed I/O and fails when
the complete default set is removed. This limitation was reproduced by the M0
spike and is tracked explicitly in `PROGRESS.md`. Do not weaken the remaining
boundary by setting the server container privileged or adding `CAP_SYS_ADMIN`.

## Network

NFSv4.1 uses TCP 2049 only. There is no NFSv3, rpcbind, statd, mountd, or UDP endpoint. The supplied NetworkPolicy is an example that allows TCP 2049 from node addresses because kubelet mount traffic originates from host network namespaces, not consumer pod IPs. Replace its broad node CIDR with the actual node CIDRs for the cluster before production use.

`rootSquash=true` is the default. Disabling it lets client root act as server root and is unsafe across tenants.

## Availability and deletion

Data exists on one node. Finalizers protect the Service ClusterIP and server Deployment, but they do not add replication. Maintain backups. `archiveOnDelete=true` protects against accidental PVC deletion by moving data instead of removing it; archives still consume local disk and need an operator retention policy.
