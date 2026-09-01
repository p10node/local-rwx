# Migration

Migration changes storage plumbing; it does not create a backup. Stop writers, take a verified backup, and preserve ownership/mode/extended attributes. Test with a disposable copy before touching the only copy of data.

local-rwx v0.3 does not ship a `--adopt` command. Adoption is therefore explicit Kubernetes PV administration, documented below, rather than a controller flag that could accidentally claim the wrong directory. A future `--adopt` implementation must validate path containment, node identity, ownership, reclaim policy, immutable NFS endpoint identity, and collision-free PV/PVC binding before it is safe.

## Common inventory

```sh
kubectl get sc
kubectl get pv -o wide
kubectl get pvc -A -o wide
kubectl get nodes -L local-rwx.p10node.io/storage
```

Record the source PV YAML, backing node/path or NFS server/path, access modes, reclaim policy, requested capacity, UID/GID/mode, and application shutdown procedure.

## From local-path-provisioner to `local-rwx-hostpath`

Both designs keep data on one node. Dynamic provisioning creates a new empty directory; it does not adopt the old local-path directory automatically.

Recommended no-copy procedure:

1. Stop the application and change the source PV reclaim policy to `Retain` before deleting its claim:

   ```sh
   WORKLOAD=my-deployment
   SOURCE_PV=$(kubectl -n "$CLAIM_NAMESPACE" get pvc "$CLAIM_NAME" -o jsonpath='{.spec.volumeName}')
   kubectl patch pv "$SOURCE_PV" -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
   kubectl -n "$CLAIM_NAMESPACE" scale deployment/"$WORKLOAD" --replicas=0
   kubectl -n "$CLAIM_NAMESPACE" delete pvc "$CLAIM_NAME"
   ```

2. Inspect the retained PV for its local path and node affinity. Do not delete the directory.
3. Create a static replacement PV that points to the exact same `local.path`, keeps equivalent node affinity, uses `storageClassName: local-rwx-hostpath`, and sets `persistentVolumeReclaimPolicy: Retain`. Give it a new PV name. Do not add local-rwx controller annotations to a manually managed PV.
4. Create the replacement RWO PVC with `storageClassName: local-rwx-hostpath`, `volumeName: <replacement-pv>`, and a request no larger than PV capacity.
5. Wait for `Bound`, mount it in a disposable pod scheduled through the claim, verify data and ownership, then restart the application.

`local-rwx-hostpath` uses `WaitForFirstConsumer`; a dynamic claim stays Pending until a consuming pod exists. Static adoption must preserve the original node affinity or the scheduler can place the workload away from its data.

## From nfs-subdir-external-provisioner

There are two safe choices.

### Keep the existing NFS server and bind a static PV

This is the least disruptive option and does not use local-rwx's managed Ganesha server. Stop writers, retain the old PV, then create a static in-tree NFS PV with the existing numeric server address and subdirectory path. Bind it explicitly with `volumeName`. Its lifecycle remains the existing NFS server operator's responsibility.

### Move the directory under local-rwx management

Use this only when the directory is physically available on the chosen local-rwx data node.

1. Stop all writers and snapshot/backup the source.
2. Create a normal local-rwx PVC with matching ownership parameters and pin it to the intended node if required.
3. Mount source and destination in a controlled migration pod or on the storage host and copy with metadata preservation. Example for a trusted maintenance environment:

   ```sh
   rsync -aHAX --numeric-ids --delete-delay /source/ /destination/
   rsync -aHAXn --numeric-ids --delete /source/ /destination/
   ```

4. The dry-run must report no unexpected changes. Switch the application claim, verify it, and keep the source retained until rollback expires.

Do not point a dynamically provisioned local-rwx PV at an arbitrary old subdirectory by editing `PV.spec.nfs.path`; that field is immutable identity and the controller's archive/delete logic would not own the imported path safely.

## From archived OpenEBS dynamic NFS provisioner

First identify whether the old NFS server used a backing PVC or a host path. Preserve both the export data and its ownership metadata. The same options as nfs-subdir apply:

- bind a static PV to the still-operated old endpoint for minimum change; or
- create a local-rwx destination and copy with `rsync -aHAX --numeric-ids`, then verify with a dry run.

There is no automatic import of OpenEBS objects or Ganesha recovery state. Do not copy old server recovery metadata into local-rwx's `.local-rwx`; only application data and its filesystem metadata belong in the new PVC.

## To Longhorn

Move when the storage layer itself must survive data-node loss.

1. Install and validate Longhorn independently, including its prerequisites and backup target.
2. Create a Longhorn PVC with the application's required access mode. For shared access, verify Longhorn RWX/share-manager behavior explicitly.
3. Stop writers; copy data with metadata preservation:

   ```sh
   rsync -aHAX --numeric-ids --delete-delay /local-rwx/ /longhorn/
   rsync -aHAXn --numeric-ids --delete /local-rwx/ /longhorn/
   ```

4. Switch the workload, verify application-level consistency and writes, then retain the local-rwx source until rollback and backup checks pass.

Do not claim zero downtime unless the application supplies its own replication/migration protocol. A filesystem copy while writers are active is not a consistent database migration.

## Ownership and `fsGroup`

Preserve numeric UID/GID (`--numeric-ids`) and modes. NFS `fsGroup` does not recursively chown an existing tree the way many block-backed volume plugins do. Set `dirMode`, `uid`, and `gid` when creating a new local-rwx volume, or perform one deliberate ownership migration while the application is stopped. With `rootSquash=true`, client root may be unable to repair ownership; do it on the storage node or in a narrowly controlled migration path.
