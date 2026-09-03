# Security

## Trust model

local-rwx v0.3.0 uses NFS `sec=sys`. The server trusts numeric UID and GID values supplied by clients; it does not authenticate workloads. A workload that can reach TCP 2049 and learns another export path may impersonate file ownership. PVC UID-based paths reduce accidental discovery but are not authorization.

Use every NFS mode only in a trusted cluster. Kerberos is out of scope. Dedicated mode is experimental, disabled by default in v0.3.0, and requires the controller flag `--enable-dedicated`; it is not a security boundary and is not covered by release acceptance. It ships with one server and an exact-selector NetworkPolicy per volume that permits discovered node InternalIPs and Node pod CIDRs, but this is not workload authentication. Service source-NAT and NetworkPolicy ordering are CNI-dependent and can either make arbitrary pod traffic appear allowed or block a legitimate cross-node kernel mount.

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

On the tested containerd baseline, the requested bounding mask is
`00000000a90425ff`. After startup, Ganesha drops `CAP_SYS_RESOURCE` from its
permitted/effective sets, leaving `CapEff=00000000a80425ff`; the e2e suite
checks both masks. Capability defaults differ by runtime, so distributions
outside the tested matrix must verify the named set rather than copy these
containerd-specific masks.

Dropping all runtime-default capabilities is not currently supported: the Debian
Ganesha VFS path needs `set_threadgroups` during root-squashed I/O and fails when
the complete default set is removed. This limitation was reproduced by the M0
spike and is tracked explicitly in `agents/PROGRESS.md`. Do not weaken the remaining
boundary by setting the server container privileged or adding `CAP_SYS_ADMIN`.

## Network

The node agent holds no write access to any cluster-scoped object. It publishes free-space telemetry to a Lease named after its node in `local-rwx-server`, because RBAC cannot scope a Node write to the writer's own Node and a cluster-wide `nodes: patch` would let a compromised agent taint, label, or cordon every Node. Its host mounts are limited to read-only `/usr`, `/sbin`, `/bin`, `/proc`, and the StorageClass backing path; host `/` is not mounted, so `/var/lib/kubelet`, `/etc/kubernetes`, and `/root` are out of reach.

NFSv4.1 uses TCP 2049 only. There is no NFSv3, rpcbind, statd, mountd, or UDP endpoint. Dedicated endpoints get an exact-selector NetworkPolicy that allows TCP 2049 from discovered node InternalIP `/32` or `/128` peers and Node pod CIDRs; both source forms occur for legitimate kubelet mounts across dataplanes. It cannot portably distinguish those ranges from arbitrary pod traffic. Shared endpoints have no default NetworkPolicy because restrictive peers also broke legitimate cross-node mounts in live Calico testing. Both modes require a trusted cluster and neither policy state is a hostile-tenant boundary.

`rootSquash=true` is the default. Disabling it lets client root act as server root and is unsafe across tenants.

## Availability and deletion

Data exists on one node. Finalizers protect the Service ClusterIP and server Deployment, but they do not add replication. Maintain backups. `archiveOnDelete=true` protects against accidental PVC deletion by moving data instead of removing it; archives still consume local disk and need an operator retention policy.
