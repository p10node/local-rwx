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
