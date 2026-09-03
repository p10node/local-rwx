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
kubectl -n local-rwx-server get lease "$DATA_NODE" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/free-bytes}{" bytes path="}{.metadata.annotations.local-rwx\.p10node\.io/free-bytes-path}{" observed="}{.metadata.annotations.local-rwx\.p10node\.io/free-bytes-observed-at}{"\n"}'
kubectl -n local-rwx-system logs deployment/local-rwx-controller --since=30m
kubectl get events -A --sort-by=.lastTimestamp | tail -n 50
```

The node agent exports `local_rwx_agent_free_bytes` and atomically annotates bytes, the measured host path, and observation time. New provisioning fails closed below the StorageClass `minFreeBytes` floor (default `1Gi`), when a report is over two minutes old, or when its path differs from the StorageClass backing path. Helm derives the agent path from the immutable `local-rwx` StorageClass path during upgrades; `minFreeBytes: "0"` is the explicit opt-out. If Prometheus Operator is installed, apply both `deploy/monitoring/servicemonitor.yaml` and `deploy/monitoring/prometheusrule.yaml` for scraping plus low-space, failed-preflight, and missing-report alerts; the missing-report rule also expects kube-state-metrics. These CRD-backed objects are intentionally separate from the zero-config manifest because clusters without those CRDs must still install cleanly.

Free space by deleting data at the application layer, moving old `archived-*` directories to backup storage, or expanding the filesystem. Do not delete `.local-rwx`, active `shared/pvc-*` directories, or unknown archives merely to clear an alert. Requested PVC capacity remains advisory: the floor prevents new placement on an already-full node but does not enforce a per-PVC quota.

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

## Upgrade controller and NFS server images

Ordinary PVC provisioning validates an existing server but deliberately does not
roll it when image values drift. Leadership acquisition after a controller restart
is the explicit release upgrade boundary: the elected controller validates each
managed shared and dedicated Service, Deployment, PDB, NetworkPolicy, immutable
identity, security context, hostPath, affinity, probes, and lifecycle contract
before changing only the server image. Standby replicas do not reconcile images,
run GC/recovery, or provision volumes.

Preflight also reconciles each live Service ClusterIP against the immutable
address its managed PVs already mount, rather than against the Service's own
current value. A Service that was deleted and recreated is allocated a fresh
ClusterIP while existing PVs still point at the old one; upgrading it would leave
those mounts broken. That endpoint fails preflight with both addresses named, the
whole fleet is left untouched, and the fix is `--recover` (see below) to restore
the Service at its recorded address before retrying the upgrade. A PV whose
`local-rwx.p10node.io/service-cluster-ip` annotation and `spec.nfs.server`
disagree, or two PVs recording different addresses for one endpoint, also fail
closed: an upgrade must not pick a winner when either choice can strand a mount.

Configuration drift fails the whole fleet before anything is mutated. An endpoint
that merely has **no available replica** does not: it is left at its current
image, named in a controller log line, and reconciled at the next leadership
acquisition. That distinction matters because the image reconcile runs at leader
start — treating a down node as fleet-wide drift used to exit the controller
process, so one unavailable server stopped provisioning, garbage collection and
recovery for the entire cluster until that node came back. After recovering such
a node, restart the controller once to pick its endpoint up:

```sh
kubectl -n local-rwx-system logs deployment/local-rwx-controller | grep 'no available replica'
kubectl -n local-rwx-system rollout restart deployment/local-rwx-controller
```

1. Stop or quiesce latency-sensitive writers and inventory all endpoints. The
   controller may initiate multiple Recreate rollouts in one reconciliation, so
   assume all mounted PVCs can pause concurrently:

   ```sh
   kubectl -n local-rwx-server get deployment \
     -l app.kubernetes.io/name=local-rwx-server \
     -o custom-columns='NAME:.metadata.name,IMAGE:.spec.template.spec.containers[0].image,NODE:.metadata.annotations.local-rwx\.p10node\.io/node'
   kubectl get pv -o custom-columns='PV:.metadata.name,CLAIM:.spec.claimRef.name,SERVER:.spec.nfs.server,NODE:.metadata.annotations.local-rwx\.p10node\.io/node'
   ```

2. Upgrade through the same install surface used originally. For Helm, leave
   both tags empty to use the chart `appVersion`, or set both explicitly:

   ```sh
   helm upgrade --install local-rwx charts/local-rwx \
     --namespace local-rwx --create-namespace \
     --set controller.image.tag=v0.3.0 \
     --set server.image.tag=v0.3.0
   ```

   For the generated manifest or a Kustomize overlay, update
   `charts/local-rwx/Chart.yaml` and run `make generate`; that invocation writes
   the manifest and byte-identical Kustomize base together. Apply the same
   selected install surface that was used originally.

3. Verify controller completion, every server image, and mounted I/O before
   resuming writers:

   ```sh
   kubectl -n local-rwx-system rollout status deployment/local-rwx-controller --timeout=180s
   kubectl -n local-rwx-server get deployment \
     -l app.kubernetes.io/name=local-rwx-server \
     -o custom-columns='NAME:.metadata.name,IMAGE:.spec.template.spec.containers[0].image,READY:.status.readyReplicas'
   ```

The controller preflights the complete managed fleet before mutating any image. If
one endpoint is unsafe, every endpoint is left unchanged and controller startup
returns failure. Repair drift before retrying; do not strip finalizers or edit a
live PV endpoint to force progress.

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

The ordinary finalizer should prevent this. This automated procedure supports shared endpoints only in v0.3.0. If shared protection was manually removed, stop writers and confirm the recorded ClusterIP is not in use, then run the controller once in recovery mode. For a dedicated endpoint, restore captured resources or migrate/restore data instead of using this command:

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

## Gate E evidence for a tagged release

A tag runs `hack/gate-e-guard.sh` before anything is built or published, and it
fails closed. The rule it enforces is that a claim may never exceed its
evidence — not that every release carries benchmarks. `agents/PLAN.md` §9 puts
real-hardware benchmarks after v0.3, and no CI runner can produce them anyway:
kind runs its nodes as containers on one Docker host, so its cross-node latency
is fiction.

`docs/benchmarks.md` is therefore mandatory either way, and declares which of
the two accepted states the release is in.

### State 1 — this release publishes no performance number

```text
GATE_E_STATUS: NO_PUBLISHED_BENCHMARK
GATE_E_REASON: <what is missing, in one sentence a reader can check>
```

The guard then refuses unless all of these hold, so the declaration cannot be
used to smuggle a claim through:

- `GATE_E_REASON` is present and non-empty.
- No `GATE_E_HARDWARE`, `GATE_E_RESULTS`, `GATE_E_RESULTS_SHA256` or
  `GATE_E_REPRODUCE` line is also set, and `docs/benchmarks.csv` does not exist.
  Half-evidence reads as measured and nothing checks it.
- Neither `docs/benchmarks.md` itself, nor `README.md`, nor
  `docs/comparison.md` contains a performance figure: a reported percentile, a
  latency with a sub-second unit, a throughput rate, or an "N times faster"
  ratio. Durations in seconds are ignored, so a `--timeout=120s` in the
  quickstart is not a claim.

This is the current state of the repository, and `make gate-e` prints
`GATE_E_NO_CLAIM_PASS` with the reason.

### State 2 — the owner measured on qualifying hardware

`make bench` produces this state itself. It measures the cluster in the current
kube context and writes `docs/benchmarks.md` and `docs/benchmarks.csv` only when
the cluster can support the claim those numbers would make: a non-rotational
NVMe device on every node, steal time at or below one percent, inter-node round
trips above a floor a single host cannot clear, and measured Longhorn comparison
rows. Otherwise it still runs, still prints every number into
`.tmp/bench/<timestamp>/`, and refuses to publish. `make bench-smoke` exercises
the harness without publishing. See `test/bench/README.md`.

The published file carries four machine-checked lines:

```text
GATE_E_HARDWARE: 3 physical nodes, Ryzen 7 5800X, NVMe, 10GbE
GATE_E_RESULTS: docs/benchmarks.csv
GATE_E_RESULTS_SHA256: <sha256 of docs/benchmarks.csv>
GATE_E_REPRODUCE: test/bench/run.sh
```

The guard refuses the release unless all of these hold:

- `GATE_E_HARDWARE` names at least three physical nodes and does not describe a
  single-host or emulated environment (`kind`, `minikube`, `simulated`, `TBD`,
  `single host`, and similar are rejected). It cannot detect a description that
  is merely flattering, so read that line before committing it: if the nodes are
  virtual machines, say so.
- `GATE_E_RESULTS` and `GATE_E_REPRODUCE` are repository-relative paths to
  committed files, the results file is non-empty, and the reproduction script is
  executable so a reader can re-run it.
- `GATE_E_RESULTS_SHA256` matches the results file, which is what stops the prose
  and the numbers drifting apart.

Run `make gate-e` locally to check either state before tagging. Prose in the
README or `docs/comparison.md` may cite numbers only once the evidence path
passes.
