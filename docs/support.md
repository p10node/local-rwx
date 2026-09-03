# Compatibility and support policy

## Kubernetes versions

local-rwx supports the current Kubernetes minor and the previous two minors (n-2). CI must test each supported minor before a release. A release is not supported on an older minor merely because its YAML parses there.

The exact version matrix belongs in release notes and CI. Until those jobs are green for v0.3.0, this repository is a pre-release candidate and makes no published compatibility claim.

## Distribution and networking matrix

The maintained matrix is:

- distributions: kind (correctness CI), k3s, RKE2, Talos, kubeadm, and EKS on bare metal;
- service routing: kube-proxy iptables, kube-proxy IPVS, and Cilium kube-proxy replacement;
- for every row: verify an NFSv4.1 client exists on each consumer node and the Service ClusterIP is reachable on TCP 2049 from the node/host network namespace.

kind proves controller and mount correctness only. It does not provide real cross-node performance evidence because its nodes share one Docker host/VM.

A matrix row is supported only after its named checks have recorded evidence. Untested rows remain open; documentation must not infer support from Kubernetes API compatibility alone.

### Recorded evidence

| Row | Kubernetes | Dataplane | Named checks | Date |
|---|---|---|---|---|
| kind (correctness CI) | 1.35, 1.36, 1.37 | Calico | full lifecycle e2e, packaging acceptance | continuous |
| k3s on Ubuntu 24.04 | 1.36.4+k3s1 | flannel VXLAN, kube-proxy iptables | both, plus lifecycle | 2026-09-03 |

The k3s row was measured on three x86-64 KVM guests running Ubuntu 24.04.4 with kernel
6.8.0-138. On every node the NFSv4.1 client was verified present and the Service ClusterIP was
reachable on TCP 2049 **from the host network namespace**, while the Service DNS name was not
resolvable there — which is exactly why `PV.spec.nfs.server` records the ClusterIP and never a
name. The same run exercised cross-node ReadWriteMany between two consumers both remote from
the data node, a server restart that kept the FSID, the mounts and the consumer pods with no
`ESTALE`, `hostpath` `WaitForFirstConsumer` placing three StatefulSet volumes on three nodes
with matching per-PV node affinity, and the free-space floor failing closed and recovering on
its own. `agents/PROGRESS.md` holds the commands and output.

Every other row — RKE2, Talos, kubeadm, EKS on bare metal, IPVS, and Cilium with kube-proxy
replacement — is still open. Cilium is the one most likely to break host-netns ClusterIP
access, so it must be measured rather than assumed.

## Compatibility boundary and SemVer

SemVer applies to user-visible behavior and persisted storage identity. `PV.spec.nfs` compatibility is the hard boundary. Changing any of these can strand mounted or retained volumes and therefore requires a breaking release and migration plan:

- Service ClusterIP allocation or preservation;
- NFS export/path layout;
- shared or dedicated FSID derivation/persistence;
- NFSv4 recovery-state location or semantics;
- hostpath PV node-affinity interpretation.

Changing a StorageClass does not rewrite existing PVs. In particular, `PV.spec.mountOptions` is fixed at provision time.

Every release must install N-1, provision and mount a volume, upgrade controller and server images, and prove existing consumers remain mounted and writable without `ESTALE` or restart.

## Support commitments

After the first public release, maintainers intend to:

- triage new issues within seven days;
- acknowledge private security reports within 48 hours;
- publish at least one release per quarter, including dependency-only maintenance releases when appropriate.

These are targets, not a paid SLA. If maintainers cannot sustain them, this file and the README must be changed before the promise is missed repeatedly.

## Project policy

- Apache-2.0 license.
- Developer Certificate of Origin (DCO), not a CLA.
- Linux Kubernetes nodes only; no Windows-node support.
- NFS `sec=sys`; no Kerberos and no hostile multi-tenant authentication claim.
- No replication, synchronous HA, distributed filesystem, or backup retention engine.
