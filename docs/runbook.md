# Operations runbook

local-rwx provides access to data on one node; it does not replicate that data. Commands below assume the generated installation names (`local-rwx-system` and `local-rwx-server`). Set the claim namespace and name first:

```sh
CLAIM_NAMESPACE=default
CLAIM_NAME=shared
PV=$(kubectl -n "$CLAIM_NAMESPACE" get pvc "$CLAIM_NAME" -o jsonpath='{.spec.volumeName}')
DATA_NODE=$(kubectl get pv "$PV" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/node}')
ROOT_PATH=$(kubectl get pv "$PV" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/root-path}')
printf 'pv=%s node=%s root=%s\n' "$PV" "$DATA_NODE" "$ROOT_PATH"
```

Do not remove a Service or Deployment finalizer while a PV references it. `PV.spec.nfs.server`, the export path, and the FSID are compatibility state.

## Storage node permanently dead

The volume is unavailable until the original disk is reachable again or its data is restored. local-rwx cannot reconstruct data from another node.

1. Stop writers and identify every affected PV:

   ```sh
   kubectl get pv -o json | python3 -c '
   import json, sys
   node = sys.argv[1]
   for pv in json.load(sys.stdin)["items"]:
       a = pv.get("metadata", {}).get("annotations", {})
       if a.get("local-rwx.p10node.io/node") == node:
           print(pv["metadata"]["name"])
   ' "$DATA_NODE"
   ```

2. Recover the original filesystem by moving the disk, repairing the node, or restoring a backup onto the same `ROOT_PATH` on a replacement node. Preserve `.local-rwx/shared-export-fsid` and `.local-rwx/ganesha-recov` with the volume directories.
3. Give the replacement node the old Kubernetes node name when possible. The current recovery path treats the recorded node annotation and PV node affinity as immutable. If that identity cannot be restored, create replacement PVCs and restore/copy data; do not hand-edit `PV.spec.nfs`.
4. Label the recovered node if the installation uses an allowlist:

   ```sh
   kubectl label node "$DATA_NODE" local-rwx.p10node.io/storage=true --overwrite
   kubectl uncordon "$DATA_NODE"
   kubectl -n local-rwx-server rollout status deployment/"local-rwx-$DATA_NODE" --timeout=180s
   ```

5. Verify reads and writes from a disposable consumer before resuming applications.

If neither the disk nor a backup exists, the data is lost. Finalizers and archive-on-delete do not protect against node or disk loss.

## Node drain

A server is pinned to its data node. With the default `hard` NFS mount, client I/O waits while the server is unavailable instead of returning unsafe short I/O errors.

1. Find and stop or move consumers before touching the server node:

   ```sh
   kubectl cordon "$DATA_NODE"
   kubectl get pods -A -o wide --field-selector spec.nodeName="$DATA_NODE"
   kubectl get pv "$PV" -o wide
   ```

2. Scale down or delete workloads using affected PVCs and wait for their pods to terminate. Do not delete the NFS server first.
3. Drain only after consumers have unmounted:

   ```sh
   kubectl drain "$DATA_NODE" --ignore-daemonsets --delete-emptydir-data
   ```

4. After maintenance:

   ```sh
   kubectl uncordon "$DATA_NODE"
   kubectl -n local-rwx-server rollout status deployment/"local-rwx-$DATA_NODE" --timeout=180s
   ```

A permanent node move is not a normal drain; use the dead-node procedure.

## Disk full

Directory-backed volumes have advisory capacity. One PVC can fill the backing filesystem and affect every volume on the node and the kubelet.

```sh
kubectl describe node "$DATA_NODE"
kubectl -n local-rwx-system logs deployment/local-rwx-controller --since=30m
kubectl get events -A --sort-by=.lastTimestamp | tail -n 50
```

Free space by deleting data at the application layer, moving old `archived-*` directories to backup storage, or expanding the filesystem. Do not delete `.local-rwx`, active `shared/pvc-*` directories, or unknown archives merely to clear an alert. Capacity enforcement and automatic low-space refusal are not available until their release gate is proven; monitor the host filesystem independently.

## Server OOMKilled or evicted

```sh
SERVER="local-rwx-$DATA_NODE"
kubectl -n local-rwx-server describe deployment "$SERVER"
kubectl -n local-rwx-server get pods -l "local-rwx.p10node.io/server=$SERVER" -o wide
kubectl -n local-rwx-server get events --sort-by=.lastTimestamp | tail -n 30
kubectl -n local-rwx-server logs deployment/"$SERVER" --previous
kubectl -n local-rwx-server rollout status deployment/"$SERVER" --timeout=180s
```

Server pods request resources so they are not BestEffort. Do not add a tight memory limit: an OOMKill interrupts every volume served by that pod. Existing hard-mounted consumers should resume after the same server returns with the persisted FSID and recovery state.

## `ESTALE` after restart

`ESTALE` is a correctness failure, not an expected retry condition. Before restarting clients or deleting anything, collect:

```sh
SERVER="local-rwx-$DATA_NODE"
kubectl get pv "$PV" -o yaml > "${PV}-pv.yaml"
kubectl -n local-rwx-server get service,deployment,pod -l "local-rwx.p10node.io/server=$SERVER" -o yaml > "${PV}-server.yaml"
kubectl -n local-rwx-server logs deployment/"$SERVER" > "${PV}-ganesha.log"
kubectl -n local-rwx-system logs deployment/local-rwx-controller > "${PV}-controller.log"
```

On the data node, preserve and inspect `$ROOT_PATH/.local-rwx/shared-export-fsid` and `$ROOT_PATH/.local-rwx/ganesha-recov`. A changed/missing FSID, recovery tree, node, or root path explains the failure. Restore those values from the original disk or backup; do not assign a new FSID to make a pod start.

## Recover a forcibly deleted immutable Service

The ordinary finalizer should prevent this. If protection was manually removed, stop writers and confirm the recorded ClusterIP is not in use, then run the controller once in recovery mode:

```sh
kubectl -n local-rwx-system patch deployment local-rwx-controller --type=json \
  -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--recover"}]'
kubectl -n local-rwx-system rollout status deployment/local-rwx-controller --timeout=180s
kubectl -n local-rwx-system logs deployment/local-rwx-controller | grep 'recovered immutable NFS endpoints'
```

After success, remove only the temporary argument added above (or reapply the released installation artifact) and verify mounted I/O. Recovery fails closed if PV records conflict or Kubernetes cannot reserve the original IP.

## Uninstall

The safe order is consumers, PVC/PVs, server endpoints, controller, namespaces. Reversing it can leave `hard` mounts hung until the server returns or the node reboots.

1. Inventory managed PVs and their claims:

   ```sh
   kubectl get pv -o custom-columns='PV:.metadata.name,CLAIM_NS:.spec.claimRef.namespace,CLAIM:.spec.claimRef.name,PROVISIONER:.metadata.annotations.local-rwx\.p10node\.io/provisioner'
   ```

2. Scale down/delete all consumers, then delete PVCs intentionally. Wait for PV deletion and archive/remove completion.
3. Confirm no managed PV remains:

   ```sh
   kubectl get pv -o json | python3 -c '
   import json, sys
   managed = [p["metadata"]["name"] for p in json.load(sys.stdin)["items"]
              if p.get("metadata", {}).get("annotations", {}).get("local-rwx.p10node.io/provisioner") == "local-rwx.p10node.io/provisioner"]
   print("\n".join(managed))
   raise SystemExit(bool(managed))
   '
   ```

4. Remove the installation through the same package manager used to install it (`helm uninstall local-rwx -n local-rwx`, or `kubectl delete -f ...`). Keep the backing root and archives until backup/retention decisions are complete.
