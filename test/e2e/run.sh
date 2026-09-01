#!/usr/bin/env bash
set -euo pipefail

cluster=${LOCAL_RWX_E2E_CLUSTER:-local-rwx-e2e}
node_image=${LOCAL_RWX_E2E_NODE_IMAGE:-}
context=kind-$cluster
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
results=${LOCAL_RWX_E2E_RESULTS:-$root/.tmp/e2e}
server_ns=local-rwx-server
controller_ns=local-rwx-system
test_ns=local-rwx-e2e
controller_image=ghcr.io/p10node/local-rwx-controller:v0.1.0
server_image=ghcr.io/p10node/local-rwx-server:v0.1.0
tools_image=local-rwx-tools:e2e
mkdir -p "$results"
exec > >(tee "$results/run.log") 2>&1

with_timeout() {
  local seconds=$1
  shift
  python3 - "$seconds" "$@" <<'PY'
import subprocess, sys
seconds = float(sys.argv[1])
try:
    completed = subprocess.run(sys.argv[2:], timeout=seconds)
except subprocess.TimeoutExpired:
    print(f"timed out after {seconds:g}s: {' '.join(sys.argv[2:])}", file=sys.stderr)
    raise SystemExit(124)
raise SystemExit(completed.returncode)
PY
}

cleanup() (
  set +e
  if kind get clusters 2>/dev/null | grep -Fxq "$cluster"; then
    with_timeout 120 kubectl --context "$context" -n "$test_ns" delete pod --all --ignore-not-found --wait=true >/dev/null 2>&1
    kubectl --context "$context" -n "$server_ns" get service -o name 2>/dev/null | while read -r resource; do
      kubectl --context "$context" -n "$server_ns" patch "$resource" --type=merge -p='{"metadata":{"finalizers":[]}}' >/dev/null 2>&1
    done
    kubectl --context "$context" -n "$server_ns" get deployment -o name 2>/dev/null | while read -r resource; do
      kubectl --context "$context" -n "$server_ns" patch "$resource" --type=merge -p='{"metadata":{"finalizers":[]}}' >/dev/null 2>&1
    done
    kind delete cluster --name "$cluster"
  fi
)
trap cleanup EXIT

pass() { printf 'PASS: %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

wait_pvc_bound() {
  local claim=$1
  with_timeout 180 kubectl --context "$context" -n "$test_ns" wait pvc/"$claim" --for=jsonpath='{.status.phase}'=Bound --timeout=175s
}

wait_pv_deleted() {
  local pv=$1
  local deadline=$((SECONDS + 180))
  while kubectl --context "$context" get pv "$pv" >/dev/null 2>&1; do
    (( SECONDS < deadline )) || fail "PV $pv was not deleted"
    sleep 2
  done
}

apply_claim() {
  local name=$1 class=$2
  kubectl --context "$context" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name
  namespace: $test_ns
spec:
  accessModes: [ReadWriteMany]
  storageClassName: $class
  resources:
    requests:
      storage: 64Mi
EOF
}

apply_claim_on_node() {
  local name=$1 class=$2 node=$3
  kubectl --context "$context" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name
  namespace: $test_ns
  annotations:
    local-rwx.p10node.io/node: $node
spec:
  accessModes: [ReadWriteMany]
  storageClassName: $class
  resources:
    requests:
      storage: 64Mi
EOF
}

apply_consumer() {
  local name=$1 claim=$2 node=$3
  kubectl --context "$context" apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $name
  namespace: $test_ns
spec:
  nodeName: $node
  restartPolicy: Never
  containers:
  - name: shell
    image: $tools_image
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c", "sleep 3600"]
    volumeMounts:
    - {name: data, mountPath: /data}
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: $claim}
EOF
}

printf '\n== build images ==\n'
docker build -t "$controller_image" -f "$root/build/controller/Dockerfile" "$root"
docker build -t "$server_image" "$root/build/server"
docker build -t "$tools_image" -f "$root/hack/spike/tools.Dockerfile" "$root"

printf '\n== fresh three-node cluster ==\n'
cleanup
kind_create=(kind create cluster --name "$cluster" --config "$root/test/e2e/kind.yaml" --wait 120s)
if [ -n "$node_image" ]; then
  kind_create+=(--image "$node_image")
fi
"${kind_create[@]}"
kind load docker-image --name "$cluster" "$controller_image" "$server_image" "$tools_image"
for node in "$cluster-worker" "$cluster-worker2"; do
  installed=false
  if docker exec "$node" test -x /sbin/mount.nfs || docker exec "$node" test -x /usr/sbin/mount.nfs; then
    installed=true
  else
    for attempt in 1 2 3; do
      if docker exec "$node" sh -c 'timeout 180 apt-get -o Acquire::Retries=3 update >/dev/null && timeout 180 env DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 install -y --no-install-recommends nfs-common >/dev/null'; then
        installed=true
        break
      fi
      printf 'retrying nfs-common install on %s (attempt %s)\n' "$node" "$attempt" >&2
      sleep 2
    done
  fi
  [ "$installed" = true ] || fail "could not install nfs-common on $node after three attempts"
  docker exec "$node" sh -c 'test -x /sbin/mount.nfs || test -x /usr/sbin/mount.nfs'
done
kubectl --context "$context" wait nodes --all --for=condition=Ready --timeout=120s

printf '\n== zero-config install ==\n'
kubectl --context "$context" apply -f "$root/deploy/manifest/local-rwx.yaml"
kubectl --context "$context" -n "$controller_ns" rollout status deployment/local-rwx-controller --timeout=180s
[ "$(kubectl --context "$context" -n "$controller_ns" get deployment local-rwx-controller -o jsonpath='{.spec.strategy.type}')" = "Recreate" ] || fail "controller rollout strategy can deadlock leader-gated readiness"
kubectl --context "$context" create namespace "$test_ns"
pass "one generated manifest installs the controller and default StorageClass"

printf '\n== shared RWX PVC across workers ==\n'
apply_claim shared local-rwx
wait_pvc_bound shared
shared_pv=$(kubectl --context "$context" -n "$test_ns" get pvc shared -o jsonpath='{.spec.volumeName}')
shared_uid=$(kubectl --context "$context" -n "$test_ns" get pvc shared -o jsonpath='{.metadata.uid}')
data_node=$(kubectl --context "$context" get pv "$shared_pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/node}')
service_ip=$(kubectl --context "$context" get pv "$shared_pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/service-cluster-ip}')
pv_server=$(kubectl --context "$context" get pv "$shared_pv" -o jsonpath='{.spec.nfs.server}')
[ -n "$service_ip" ] && [ "$service_ip" = "$pv_server" ] || fail "PV does not pin its Service ClusterIP"
[ "$data_node" != "$cluster-control-plane" ] || fail "zero-config node selection chose the untolerated control-plane"
apply_consumer consumer-a shared "$cluster-worker"
apply_consumer consumer-b shared "$cluster-worker2"
kubectl --context "$context" -n "$test_ns" wait pod/consumer-a pod/consumer-b --for=condition=Ready --timeout=180s
run_value="cross-node-$(date +%s)"
kubectl --context "$context" -n "$test_ns" exec consumer-a -- sh -c "printf '%s\\n' '$run_value' > /data/shared.txt"
read_value=$(kubectl --context "$context" -n "$test_ns" exec consumer-b -- cat /data/shared.txt)
[ "$read_value" = "$run_value" ] || fail "consumer B read $read_value instead of $run_value"
pass "RWX PVC binds and consumers on different workers share data through the Service ClusterIP"

printf '\n== server restart without ESTALE or consumer restart ==\n'
uid_a=$(kubectl --context "$context" -n "$test_ns" get pod consumer-a -o jsonpath='{.metadata.uid}')
uid_b=$(kubectl --context "$context" -n "$test_ns" get pod consumer-b -o jsonpath='{.metadata.uid}')
restart_a=$(kubectl --context "$context" -n "$test_ns" get pod consumer-a -o jsonpath='{.status.containerStatuses[0].restartCount}')
restart_b=$(kubectl --context "$context" -n "$test_ns" get pod consumer-b -o jsonpath='{.status.containerStatuses[0].restartCount}')
server_name="local-rwx-$data_node"
old_server_pod=$(kubectl --context "$context" -n "$server_ns" get pod -l "local-rwx.p10node.io/server=$server_name" -o jsonpath='{.items[0].metadata.name}')
kubectl --context "$context" -n "$server_ns" delete pod "$old_server_pod" --wait=true
kubectl --context "$context" -n "$server_ns" rollout status deployment/"$server_name" --timeout=180s
restart_read=$(with_timeout 120 kubectl --context "$context" -n "$test_ns" exec consumer-b -- cat /data/shared.txt)
[ "$restart_read" = "$run_value" ] || fail "mounted client did not recover after server restart: $restart_read"
kubectl --context "$context" -n "$test_ns" exec consumer-a -- sh -c "printf '%s\\n' recovered >> /data/shared.txt"
[ "$(kubectl --context "$context" -n "$test_ns" get pod consumer-a -o jsonpath='{.metadata.uid}')" = "$uid_a" ]
[ "$(kubectl --context "$context" -n "$test_ns" get pod consumer-b -o jsonpath='{.metadata.uid}')" = "$uid_b" ]
[ "$(kubectl --context "$context" -n "$test_ns" get pod consumer-a -o jsonpath='{.status.containerStatuses[0].restartCount}')" = "$restart_a" ]
[ "$(kubectl --context "$context" -n "$test_ns" get pod consumer-b -o jsonpath='{.status.containerStatuses[0].restartCount}')" = "$restart_b" ]
for consumer in consumer-a consumer-b; do
  ! kubectl --context "$context" -n "$test_ns" logs "$consumer" 2>&1 | grep -Eiq 'ESTALE|stale file handle'
done
pass "server restart preserves existing mounts with no ESTALE and no consumer restart"

printf '\n== controller restart during provisioning ==\n'
server_pod_before_provision=$(kubectl --context "$context" -n "$server_ns" get pod -l "local-rwx.p10node.io/server=$server_name" -o jsonpath='{.items[0].metadata.uid}')
apply_claim_on_node restart local-rwx "$data_node"
restart_uid=$(kubectl --context "$context" -n "$test_ns" get pvc restart -o jsonpath='{.metadata.uid}')
job_name="pvc-$restart_uid-mkdir"
job_name=${job_name:0:63}
job_deadline=$((SECONDS + 120))
until kubectl --context "$context" -n "$server_ns" get job "$job_name" >/dev/null 2>&1; do
  (( SECONDS < job_deadline )) || fail "directory operation Job $job_name never appeared"
  sleep 0.2
done
old_controller=$(kubectl --context "$context" -n "$controller_ns" get pod -l app.kubernetes.io/name=local-rwx-controller -o jsonpath='{.items[0].metadata.name}')
kubectl --context "$context" -n "$controller_ns" delete pod "$old_controller" --wait=true
kubectl --context "$context" -n "$controller_ns" rollout status deployment/local-rwx-controller --timeout=180s
wait_pvc_bound restart
restart_pv=$(kubectl --context "$context" -n "$test_ns" get pvc restart -o jsonpath='{.spec.volumeName}')
claim_pv_count=$(kubectl --context "$context" get pv -o json | python3 -c 'import json,sys; uid=sys.argv[1]; print(sum(pv.get("spec",{}).get("claimRef",{}).get("uid")==uid for pv in json.load(sys.stdin)["items"]))' "$restart_uid")
[ "$claim_pv_count" -eq 1 ] || fail "controller restart created $claim_pv_count PVs for one PVC"
[ -n "$restart_pv" ] || fail "restart PVC has no PV"
server_pod_after_provision=$(kubectl --context "$context" -n "$server_ns" get pod -l "local-rwx.p10node.io/server=$server_name" -o jsonpath='{.items[0].metadata.uid}')
[ "$server_pod_before_provision" = "$server_pod_after_provision" ] || fail "provisioning another shared PVC restarted Ganesha"
pass "controller restart is idempotent; shared provisioning leaves one PV and does not restart Ganesha"

printf '\n== archive-on-delete preserves data ==\n'
kubectl --context "$context" -n "$test_ns" delete pod consumer-a consumer-b --wait=true
kubectl --context "$context" -n "$test_ns" delete pvc shared --wait=true
wait_pv_deleted "$shared_pv"
archive_count=$(docker exec "$data_node" sh -c "find /var/lib/local-rwx -maxdepth 1 -type d -name 'archived-local-rwx-e2e-shared-*' | wc -l")
[ "$archive_count" -eq 1 ] || fail "expected one archived shared directory, found $archive_count"
archive_value=$(docker exec "$data_node" sh -c "cat /var/lib/local-rwx/archived-local-rwx-e2e-shared-*/shared.txt")
printf '%s' "$archive_value" | grep -Fq "$run_value" || fail "archived data is not readable"
pass "archiveOnDelete=true preserves the backing data under an archive name"

printf '\n== archive-on-delete false removes data ==\n'
kubectl --context "$context" apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: local-rwx-delete}
provisioner: local-rwx.p10node.io/provisioner
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  mode: shared
  path: /var/lib/local-rwx
  archiveOnDelete: "false"
  rootSquash: "true"
EOF
apply_claim remove local-rwx-delete
wait_pvc_bound remove
remove_pv=$(kubectl --context "$context" -n "$test_ns" get pvc remove -o jsonpath='{.spec.volumeName}')
remove_uid=$(kubectl --context "$context" -n "$test_ns" get pvc remove -o jsonpath='{.metadata.uid}')
remove_node=$(kubectl --context "$context" get pv "$remove_pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/node}')
apply_consumer remover remove "$remove_node"
kubectl --context "$context" -n "$test_ns" wait pod/remover --for=condition=Ready --timeout=180s
kubectl --context "$context" -n "$test_ns" exec remover -- sh -c 'echo delete-me > /data/remove.txt'
kubectl --context "$context" -n "$test_ns" delete pod remover --wait=true
kubectl --context "$context" -n "$test_ns" delete pvc remove --wait=true
wait_pv_deleted "$remove_pv"
! docker exec "$remove_node" test -e "/var/lib/local-rwx/shared/pvc-$remove_uid" || fail "archiveOnDelete=false left the backing directory"
pass "archiveOnDelete=false removes the backing directory"

printf '\n== load-bearing Service deletion protection ==\n'
restart_node=$(kubectl --context "$context" get pv "$restart_pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/node}')
protected_service="local-rwx-$restart_node"
service_uid=$(kubectl --context "$context" -n "$server_ns" get service "$protected_service" -o jsonpath='{.metadata.uid}')
protected_ip=$(kubectl --context "$context" -n "$server_ns" get service "$protected_service" -o jsonpath='{.spec.clusterIP}')
kubectl --context "$context" -n "$server_ns" delete service "$protected_service" --wait=false
sleep 2
[ -n "$(kubectl --context "$context" -n "$server_ns" get service "$protected_service" -o jsonpath='{.metadata.deletionTimestamp}')" ] || fail "Service deletion was not held"
[ "$(kubectl --context "$context" -n "$server_ns" get service "$protected_service" -o jsonpath='{.metadata.uid}')" = "$service_uid" ]
[ "$(kubectl --context "$context" -n "$server_ns" get service "$protected_service" -o jsonpath='{.spec.clusterIP}')" = "$protected_ip" ]
pass "Service finalizer blocks deletion while a PV still references its immutable ClusterIP"

printf '\n== immutable ClusterIP recovery ==\n'
kubectl --context "$context" -n "$server_ns" patch service "$protected_service" --type=merge -p='{"metadata":{"finalizers":[]}}'
with_timeout 60 kubectl --context "$context" -n "$server_ns" wait --for=delete service/"$protected_service" --timeout=55s
apply_claim_on_node blocked local-rwx "$restart_node"
event_deadline=$((SECONDS + 60))
until kubectl --context "$context" -n "$test_ns" get events --field-selector involvedObject.name=blocked -o json | python3 -c 'import json,sys; events=json.load(sys.stdin)["items"]; assert any("--recover" in e.get("message", "") for e in events), events' >/dev/null 2>&1; do
  (( SECONDS < event_deadline )) || fail "missing Service failure did not emit an actionable --recover PVC Event"
  sleep 1
done
[ "$(kubectl --context "$context" -n "$test_ns" get pvc blocked -o jsonpath='{.status.phase}')" != "Bound" ] || fail "ordinary provisioning replaced a missing immutable Service with a new ClusterIP"
pass "ordinary provisioning refuses to replace a missing immutable endpoint"
kubectl --context "$context" -n "$controller_ns" patch deployment local-rwx-controller --type=json -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--recover"}]'
kubectl --context "$context" -n "$controller_ns" rollout status deployment/local-rwx-controller --timeout=180s
recovery_deadline=$((SECONDS + 120))
until recovered_ip=$(kubectl --context "$context" -n "$server_ns" get service "$protected_service" -o jsonpath='{.spec.clusterIP}' 2>/dev/null); do
  (( SECONDS < recovery_deadline )) || fail "--recover did not recreate $protected_service"
  sleep 1
done
[ "$recovered_ip" = "$protected_ip" ] || fail "--recover changed immutable ClusterIP $protected_ip to $recovered_ip"
recovery_logs=$(kubectl --context "$context" -n "$controller_ns" logs deployment/local-rwx-controller)
case "$recovery_logs" in
  *"recovered immutable NFS endpoints from PV annotations"*) ;;
  *) fail "controller logs do not confirm immutable endpoint recovery" ;;
esac
wait_pvc_bound blocked
apply_consumer recovered restart "$cluster-worker"
kubectl --context "$context" -n "$test_ns" wait pod/recovered --for=condition=Ready --timeout=180s
kubectl --context "$context" -n "$test_ns" exec recovered -- sh -c 'echo recovered-endpoint > /data/recovery.txt && grep -Fx recovered-endpoint /data/recovery.txt'
pass "--recover recreates the deleted Service at the PV-recorded ClusterIP and restores mounts"

printf '\nALL_E2E_CHECKS_PASS\n'
