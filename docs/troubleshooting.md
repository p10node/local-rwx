# Troubleshooting

## PVC stays Pending

Inspect the PVC Events first:

```sh
kubectl describe pvc <name>
kubectl -n local-rwx-system logs deployment/local-rwx-controller
```

The controller emits actionable Events for unsupported StorageClass parameters, unavailable nodes, server reconciliation, and directory-operation failures. Confirm that an explicit `nodeName` or `local-rwx.p10node.io/node` value names a Ready, schedulable node.

## Pod reports an NFS mount failure or hangs

Every consumer node needs `mount.nfs`:

```sh
command -v mount.nfs
# Debian/Ubuntu
sudo apt-get install nfs-common
# RHEL/Fedora
sudo dnf install nfs-utils
```

The installed preflight agent checks this prerequisite every minute and emits `NFSClientUnavailable` Warning Events. Confirm `daemonset/local-rwx-agent` is Ready and inspect its pod logs if `kubectl -n local-rwx-server get lease <node>` lacks `local-rwx.p10node.io/free-bytes`. The telemetry is on that Lease, not on the Node object.

If the helper exists, verify from the node host network namespace that the PV's `spec.nfs.server` ClusterIP is reachable on TCP 2049. Do not replace it with Service DNS: kubelet mounts from the host namespace, which commonly cannot resolve cluster Service names.

## Pod Security admission rejects the server

Apply the generated namespace labels and do not move server workloads into a baseline/restricted namespace. `local-rwx-server` intentionally uses Pod Security privileged enforcement while the container remains non-privileged, retains the runtime-default capability set required by the tested Ganesha VFS path, and explicitly adds only `DAC_READ_SEARCH` and `SYS_RESOURCE`.

## `ESTALE` after a server restart

Do not delete `.local-rwx/shared-export-fsid` or `.local-rwx/ganesha-recov` under the backing hostPath. Verify that the server Deployment still mounts the same node and path. Collect controller and Ganesha logs before restarting consumers; an ordinary server Pod restart is expected to recover without stale handles.

## Service is stuck Terminating

That is the load-bearing finalizer working: existing PVs contain its immutable ClusterIP. Do not remove the finalizer while PVs reference it. If protection was forcibly removed and the Service vanished, follow the `--recover` procedure in `README.md`; recovery must reserve exactly the ClusterIP stored in each PV.

## Node drain or failure

The server is pinned to the data node. Draining or losing that node makes its volumes unavailable by design. Uncordon/recover the same node, or restore data from backup. Do not reschedule the server to an empty node and expect the data to follow.
