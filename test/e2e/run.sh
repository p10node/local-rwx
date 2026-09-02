#!/usr/bin/env bash
set -euo pipefail

cluster=${LOCAL_RWX_E2E_CLUSTER:-local-rwx-e2e}
node_image=${LOCAL_RWX_E2E_NODE_IMAGE:-kindest/node:v1.35.0}
context=kind-$cluster
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
results=${LOCAL_RWX_E2E_RESULTS:-$root/.tmp/e2e}
# Experimental dedicated-mode isolation. Off by default: it is descoped from the
# supported v0.3.0 surface, so it must not gate a release.
run_dedicated=${LOCAL_RWX_E2E_DEDICATED:-0}
dedicated_isolation_ok=true
server_ns=local-rwx-server
controller_ns=local-rwx-system
test_ns=local-rwx-e2e
controller_image=ghcr.io/p10node/local-rwx-controller:v0.3.0
server_image=ghcr.io/p10node/local-rwx-server:v0.3.0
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
    if kubectl --context "$context" get namespace "$test_ns" >/dev/null 2>&1; then
      kubectl --context "$context" delete namespace "$test_ns" --wait=true --timeout=180s >/dev/null 2>&1
    fi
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
calico_manifest="$results/calico-v3.31.6.yaml"
curl -fsSL https://raw.githubusercontent.com/projectcalico/calico/v3.31.6/manifests/calico.yaml -o "$calico_manifest"
python3 - "$calico_manifest" <<'PY'
import hashlib, pathlib, sys
actual = hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest()
expected = "34012557637766d4367f0e7d2ea8b6507fca6df68e08b87fcdcd527f689e2637"
assert actual == expected, f"Calico manifest checksum {actual} != {expected}"
PY
kubectl --context "$context" apply -f "$calico_manifest"
kubectl --context "$context" -n kube-system rollout status daemonset/calico-node --timeout=600s
kubectl --context "$context" -n kube-system rollout status deployment/calico-kube-controllers --timeout=600s
kind load docker-image --name "$cluster" "$controller_image" "$server_image" "$tools_image"
for node in "$cluster-control-plane" "$cluster-worker" "$cluster-worker2"; do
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
kubectl --context "$context" -n "$controller_ns" patch deployment local-rwx-controller --type=json -p='[
  {"op":"replace","path":"/spec/template/spec/containers/0/args/2","value":"--shared-server-gc-grace=10s"},
  {"op":"replace","path":"/spec/template/spec/containers/0/args/3","value":"--shared-server-gc-interval=2s"}
]'
kubectl --context "$context" -n "$controller_ns" rollout status deployment/local-rwx-controller --timeout=180s
kubectl --context "$context" -n "$server_ns" rollout status daemonset/local-rwx-agent --timeout=180s
[ "$(kubectl --context "$context" get storageclass local-rwx-hostpath -o jsonpath='{.volumeBindingMode}')" = "WaitForFirstConsumer" ] || fail "hostpath StorageClass is not WaitForFirstConsumer"
for node in "$cluster-control-plane" "$cluster-worker" "$cluster-worker2"; do
  deadline=$((SECONDS + 60))
  until [ -n "$(kubectl --context "$context" -n "$server_ns" get lease "$node" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/free-bytes}' 2>/dev/null)" ] &&
    [ "$(kubectl --context "$context" -n "$server_ns" get lease "$node" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/free-bytes-path}' 2>/dev/null)" = "/var/lib/local-rwx" ] &&
    [ -n "$(kubectl --context "$context" -n "$server_ns" get lease "$node" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/free-bytes-observed-at}' 2>/dev/null)" ]; do
    (( SECONDS < deadline )) || fail "agent did not publish a complete free-space lease for $node"
    sleep 1
  done
  [ -z "$(kubectl --context "$context" get node "$node" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/free-bytes}')" ] || fail "agent wrote free-space telemetry onto Node $node; it must only write its namespaced lease"
done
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

printf '\n== hostpath StatefulSet uses WFFC and per-PV node affinity ==\n'
apply_claim hostpath-wffc-probe local-rwx-hostpath
sleep 5
[ "$(kubectl --context "$context" -n "$test_ns" get pvc hostpath-wffc-probe -o jsonpath='{.status.phase}')" = "Pending" ] || fail "unconsumed hostpath PVC did not remain Pending"
[ -z "$(kubectl --context "$context" -n "$test_ns" get pvc hostpath-wffc-probe -o jsonpath='{.spec.volumeName}')" ] || fail "unconsumed hostpath PVC was bound before a pod was scheduled"
kubectl --context "$context" -n "$test_ns" delete pvc hostpath-wffc-probe --wait=true
kubectl --context "$context" -n "$test_ns" apply -f - <<EOF
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: hostpath}
spec:
  serviceName: hostpath
  replicas: 3
  podManagementPolicy: Parallel
  selector: {matchLabels: {app: hostpath}}
  template:
    metadata: {labels: {app: hostpath}}
    spec:
      containers:
      - name: shell
        image: $tools_image
        imagePullPolicy: IfNotPresent
        command: ["/bin/sh", "-c", "echo \$HOSTNAME > /data/owner && sleep 3600"]
        volumeMounts: [{name: data, mountPath: /data}]
  volumeClaimTemplates:
  - metadata: {name: data, labels: {app: hostpath}}
    spec:
      accessModes: [ReadWriteOnce]
      storageClassName: local-rwx-hostpath
      resources: {requests: {storage: 64Mi}}
EOF
kubectl --context "$context" -n "$test_ns" rollout status statefulset/hostpath --timeout=240s
kubectl --context "$context" -n "$test_ns" get pod -l app=hostpath -o json > "$results/hostpath-pods.json"
kubectl --context "$context" -n "$test_ns" get pvc -l app=hostpath -o json > "$results/hostpath-pvcs.json"
kubectl --context "$context" get pv -o json > "$results/hostpath-pvs.json"
python3 - "$results/hostpath-pods.json" "$results/hostpath-pvcs.json" "$results/hostpath-pvs.json" <<'PY'
import json, sys
pods = {p["metadata"]["name"]: p for p in json.load(open(sys.argv[1]))["items"]}
pvcs = json.load(open(sys.argv[2]))["items"]
pvs = {p["metadata"]["name"]: p for p in json.load(open(sys.argv[3]))["items"]}
assert len(pods) == len(pvcs) == 3, (pods.keys(), [p["metadata"]["name"] for p in pvcs])
assert len({p["spec"]["volumeName"] for p in pvcs}) == 3
for pvc in pvcs:
    ordinal = pvc["metadata"]["name"].rsplit("-", 1)[1]
    pod = pods[f"hostpath-{ordinal}"]
    pv = pvs[pvc["spec"]["volumeName"]]
    values = pv["spec"]["nodeAffinity"]["required"]["nodeSelectorTerms"][0]["matchExpressions"][0]["values"]
    assert values == [pod["spec"]["nodeName"]], (pvc["metadata"]["name"], values, pod["spec"]["nodeName"])
    assert "hostPath" in pv["spec"]
PY
pass "three hostpath StatefulSet claims get separate WFFC PVs with consumer-node affinity"

printf '\n== dedicated mode is descoped from the supported surface ==\n'
# Dedicated mode is experimental and off by default in v0.3.0: its per-volume
# NetworkPolicy cannot portably distinguish an authorized kernel NFS mount from
# arbitrary pod TCP after Service NAT. The default path below asserts the
# descope holds. Set LOCAL_RWX_E2E_DEDICATED=1 to run the experimental
# isolation suite instead; it does not gate a release.
kubectl --context "$context" apply -f - <<'EOF'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: local-rwx-dedicated}
provisioner: local-rwx.p10node.io/provisioner
parameters:
  mode: dedicated
  path: /var/lib/local-rwx
reclaimPolicy: Delete
volumeBindingMode: Immediate
EOF
if [ "$run_dedicated" != "1" ]; then
apply_claim dedicated-disabled local-rwx-dedicated
mode_event_deadline=$((SECONDS + 60))
until kubectl --context "$context" -n "$test_ns" get events --field-selector involvedObject.name=dedicated-disabled -o json | python3 -c 'import json,sys; assert any(e.get("reason")=="ModeNotEnabled" and e.get("type")=="Warning" for e in json.load(sys.stdin)["items"])' >/dev/null 2>&1; do
  (( SECONDS < mode_event_deadline )) || fail "disabled dedicated mode did not emit an actionable ModeNotEnabled Warning Event"
  sleep 1
done
[ "$(kubectl --context "$context" -n "$test_ns" get pvc dedicated-disabled -o jsonpath='{.status.phase}')" != "Bound" ] || fail "dedicated PVC bound while the mode is disabled"
[ -z "$(kubectl --context "$context" -n "$server_ns" get deployment -o name 2>/dev/null | grep 'local-rwx-ded-' || true)" ] || fail "a dedicated server was created while the mode is disabled"
kubectl --context "$context" -n "$test_ns" delete pvc dedicated-disabled --wait=true
pass "dedicated mode is refused with an actionable event and creates no server"
else
printf '\n== experimental dedicated isolation and cleanup (non-gating) ==\n'
kubectl --context "$context" -n "$controller_ns" patch deployment local-rwx-controller --type=json -p='[
  {"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--enable-dedicated"}
]'
kubectl --context "$context" -n "$controller_ns" rollout status deployment/local-rwx-controller --timeout=180s
dedicated_isolation_ok=true
apply_claim dedicated local-rwx-dedicated
dedicated_uid=$(kubectl --context "$context" -n "$test_ns" get pvc dedicated -o jsonpath='{.metadata.uid}')
dedicated_pv="pvc-$dedicated_uid"
dedicated_name="local-rwx-ded-$dedicated_pv"
dedicated_race_probe=dedicated-race-probe
kubectl --context "$context" -n "$test_ns" run "$dedicated_race_probe" --image="$tools_image" --restart=Never --command -- sh -c "while :; do nc -z -w 1 '$dedicated_name.$server_ns.svc' 2049 && touch /tmp/policy-bypass; sleep 0.2; done"
kubectl --context "$context" -n "$test_ns" wait pod/"$dedicated_race_probe" --for=condition=Ready --timeout=120s
wait_pvc_bound dedicated
[ "$(kubectl --context "$context" -n "$test_ns" get pvc dedicated -o jsonpath='{.spec.volumeName}')" = "$dedicated_pv" ]
kubectl --context "$context" -n "$server_ns" rollout status deployment/"$dedicated_name" --timeout=180s
dedicated_ip=$(kubectl --context "$context" -n "$server_ns" get service "$dedicated_name" -o jsonpath='{.spec.clusterIP}')
[ -n "$dedicated_ip" ]
dedicated_server_pod=$(kubectl --context "$context" -n "$server_ns" get pod -l "local-rwx.p10node.io/server=$dedicated_name" -o jsonpath='{.items[0].metadata.name}')
dedicated_server_ip=$(kubectl --context "$context" -n "$server_ns" get pod "$dedicated_server_pod" -o jsonpath='{.status.podIP}')
dedicated_server_node=$(kubectl --context "$context" -n "$server_ns" get pod "$dedicated_server_pod" -o jsonpath='{.spec.nodeName}')
[ -n "$dedicated_server_ip" ]
kubectl --context "$context" -n "$server_ns" get networkpolicy "$dedicated_name" -o yaml > "$results/$dedicated_name-networkpolicy.yaml"
apply_consumer dedicated-consumer dedicated "$cluster-worker"
kubectl --context "$context" -n "$test_ns" wait pod/dedicated-consumer --for=condition=Ready --timeout=180s
kubectl --context "$context" -n "$test_ns" exec dedicated-consumer -- sh -c 'echo dedicated-ok > /data/value && grep -Fx dedicated-ok /data/value'
if kubectl --context "$context" -n "$test_ns" exec "$dedicated_race_probe" -- test -e /tmp/policy-bypass; then
  printf 'FAIL: outsider reached dedicated NFS during endpoint startup\n' >&2
  dedicated_isolation_ok=false
fi

dedicated_probe_pods=("$dedicated_race_probe" dedicated-consumer)
for node in "$cluster-control-plane" "$cluster-worker" "$cluster-worker2"; do
  probe="dedicated-outsider-${node##*-}"
  kubectl --context "$context" -n "$test_ns" run "$probe" --image="$tools_image" --restart=Never --overrides="{\"apiVersion\":\"v1\",\"spec\":{\"nodeName\":\"$node\"}}" --command -- sh -c 'sleep 3600'
  kubectl --context "$context" -n "$test_ns" wait pod/"$probe" --for=condition=Ready --timeout=120s
  dedicated_probe_pods+=("$probe")
done

direct_deadline=$((SECONDS + 60))
while :; do
  direct_ready=true
  for probe in "${dedicated_probe_pods[@]}"; do
    if kubectl --context "$context" -n "$test_ns" exec "$probe" -- sh -c "nc -z -w 1 '$dedicated_server_ip' 2049"; then
      direct_ready=false
    fi
  done
  $direct_ready && break
  if (( SECONDS >= direct_deadline )); then
    printf 'FAIL: direct PodIP policy did not converge for every adversarial probe\n' >&2
    dedicated_isolation_ok=false
    break
  fi
  sleep 1
done

service_deadline=$((SECONDS + 60))
while (( SECONDS < service_deadline )); do
  for probe in "${dedicated_probe_pods[@]}"; do
    if kubectl --context "$context" -n "$test_ns" exec "$probe" -- sh -c "nc -z -w 1 '$dedicated_server_ip' 2049 || nc -z -w 1 '$dedicated_ip' 2049"; then
      printf 'FAIL: pod %s reached dedicated NFS over PodIP or ClusterIP (server_node=%s)\n' "$probe" "$dedicated_server_node" >&2
      dedicated_isolation_ok=false
      break 2
    fi
  done
  sleep 1
done
kubectl --context "$context" -n "$test_ns" exec dedicated-consumer -- grep -Fx dedicated-ok /data/value
if $dedicated_isolation_ok; then
  pass "dedicated mount remains usable while startup, same-consumer and all-node PodIP/ClusterIP probes are denied"
fi
kubectl --context "$context" -n "$test_ns" delete pod "${dedicated_probe_pods[@]}" --wait=true
kubectl --context "$context" -n "$test_ns" delete pvc dedicated --wait=true
wait_pv_deleted "$dedicated_pv"
dedicated_deadline=$((SECONDS + 120))
while kubectl --context "$context" -n "$server_ns" get deployment "$dedicated_name" >/dev/null 2>&1 || kubectl --context "$context" -n "$server_ns" get service "$dedicated_name" >/dev/null 2>&1 || kubectl --context "$context" -n "$server_ns" get networkpolicy "$dedicated_name" >/dev/null 2>&1 || kubectl --context "$context" -n "$server_ns" get pdb "$dedicated_name" >/dev/null 2>&1; do
  (( SECONDS < dedicated_deadline )) || fail "dedicated resources survived PVC deletion"
  sleep 2
done
pass "dedicated resources are removed after the PVC and PV are deleted"
fi

printf '\n== database label warning remains advisory ==\n'
kubectl --context "$context" -n "$test_ns" apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: database-hint
  labels: {app.kubernetes.io/name: postgresql}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: local-rwx
  resources: {requests: {storage: 64Mi}}
EOF
wait_pvc_bound database-hint
event_deadline=$((SECONDS + 60))
until kubectl --context "$context" -n "$test_ns" get events --field-selector involvedObject.name=database-hint -o json | python3 -c 'import json,sys; assert any(e.get("reason")=="DatabaseOnNFS" and e.get("type")=="Warning" for e in json.load(sys.stdin)["items"])' >/dev/null 2>&1; do
  (( SECONDS < event_deadline )) || fail "database-label Warning Event was not emitted"
  sleep 1
done
pass "database label emits a Warning Event and provisioning still succeeds"

printf '\n== server restart without ESTALE or consumer restart ==\n'
uid_a=$(kubectl --context "$context" -n "$test_ns" get pod consumer-a -o jsonpath='{.metadata.uid}')
uid_b=$(kubectl --context "$context" -n "$test_ns" get pod consumer-b -o jsonpath='{.metadata.uid}')
restart_a=$(kubectl --context "$context" -n "$test_ns" get pod consumer-a -o jsonpath='{.status.containerStatuses[0].restartCount}')
restart_b=$(kubectl --context "$context" -n "$test_ns" get pod consumer-b -o jsonpath='{.status.containerStatuses[0].restartCount}')
server_name="local-rwx-$data_node"
old_server_pod=$(kubectl --context "$context" -n "$server_ns" get pod -l "local-rwx.p10node.io/server=$server_name" -o jsonpath='{.items[0].metadata.name}')
cap_status=$(kubectl --context "$context" -n "$server_ns" exec "$old_server_pod" -- cat /proc/1/status)
cap_eff=$(printf '%s\n' "$cap_status" | awk '$1 == "CapEff:" {print $2}')
cap_bnd=$(printf '%s\n' "$cap_status" | awk '$1 == "CapBnd:" {print $2}')
[ "$cap_bnd" = "00000000a90425ff" ] || fail "unexpected Ganesha CapBnd=$cap_bnd; expected containerd baseline plus DAC_READ_SEARCH and SYS_RESOURCE"
[ "$cap_eff" = "00000000a80425ff" ] || fail "unexpected post-init Ganesha CapEff=$cap_eff; expected SYS_RESOURCE to be dropped after startup"
pass "Ganesha bounding set has the two requested additions; post-init effective set drops SYS_RESOURCE and has no SYS_ADMIN"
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

printf '\n== quiet NFSv4-only server logs ==\n'
server_logs=$(kubectl --context "$context" -n "$server_ns" logs deployment/"$protected_service" --tail=-1)
if printf '%s\n' "$server_logs" | grep -Eiq 'dbus_bus_get failed|DBUS not initialized|no usable keytab|gssd_refresh_krb5|Cannot acquire credentials for principal nfs|getclnthandle: RPC: Unknown host|Cannot register NFS V4'; then
  printf '%s\n' "$server_logs" > "$results/ganesha-noise.log"
  fail "Ganesha emitted D-Bus, Kerberos, or rpcbind noise; see $results/ganesha-noise.log"
fi
if kubectl --context "$context" -n "$server_ns" exec deployment/"$protected_service" -- sh -c "grep -hE ':[0]*006[Ff] ' /proc/net/tcp /proc/net/tcp6 /proc/net/udp /proc/net/udp6"; then
  fail "server pod exposes unused rpcbind port 111"
fi
pass "real server pod has no optional-integration failure noise and does not expose rpcbind port 111"

printf '\n== idle shared-server GC preserves live server then removes idle resources ==\n'
kubectl --context "$context" -n "$test_ns" delete pod recovered --wait=true
kubectl --context "$context" -n "$test_ns" delete pvc blocked database-hint --wait=true
sleep 14
kubectl --context "$context" -n "$server_ns" get deployment "$protected_service" >/dev/null || fail "GC removed shared server while restart PV remained"
kubectl --context "$context" -n "$server_ns" get service "$protected_service" >/dev/null || fail "GC removed shared Service while restart PV remained"
kubectl --context "$context" -n "$server_ns" get pdb "$protected_service" >/dev/null || fail "GC removed shared PDB while restart PV remained"
pass "idle-server GC does not fire while one PV remains"
kubectl --context "$context" -n "$test_ns" delete pvc restart --wait=true
wait_pv_deleted "$restart_pv"
gc_deadline=$((SECONDS + 120))
while kubectl --context "$context" -n "$server_ns" get deployment "$protected_service" >/dev/null 2>&1 || kubectl --context "$context" -n "$server_ns" get service "$protected_service" >/dev/null 2>&1 || kubectl --context "$context" -n "$server_ns" get pdb "$protected_service" >/dev/null 2>&1; do
  (( SECONDS < gc_deadline )) || fail "GC did not remove idle shared Deployment, Service, and PDB"
  sleep 2
done
pass "idle-server GC removes Deployment, Service and PDB after the last PV is gone"

printf '\n== runbook inventory and local-path no-copy migration commands ==\n'
kubectl --context "$context" get sc >/dev/null
kubectl --context "$context" get pv -o wide >/dev/null
kubectl --context "$context" get pvc -A -o wide >/dev/null
kubectl --context "$context" get nodes -L local-rwx.p10node.io/storage >/dev/null
migration_node="$cluster-worker"
kubectl --context "$context" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: migration-source}
spec:
  capacity: {storage: 64Mi}
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: migration-source
  hostPath: {path: /var/lib/local-rwx/migration-adoption, type: DirectoryOrCreate}
  nodeAffinity:
    required:
      nodeSelectorTerms:
      - matchExpressions:
        - {key: kubernetes.io/hostname, operator: In, values: [$migration_node]}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: migration-source, namespace: $test_ns}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: migration-source
  volumeName: migration-source
  resources: {requests: {storage: 64Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: my-deployment, namespace: $test_ns}
spec:
  replicas: 1
  selector: {matchLabels: {app: migration-source}}
  template:
    metadata: {labels: {app: migration-source}}
    spec:
      containers:
      - name: writer
        image: $tools_image
        imagePullPolicy: IfNotPresent
        command: ["/bin/sh", "-c", "echo migration-preserved > /data/value && sleep 3600"]
        volumeMounts: [{name: data, mountPath: /data}]
      volumes:
      - name: data
        persistentVolumeClaim: {claimName: migration-source}
EOF
kubectl --context "$context" -n "$test_ns" rollout status deployment/my-deployment --timeout=180s
CLAIM_NAMESPACE=$test_ns
CLAIM_NAME=migration-source
WORKLOAD=my-deployment
SOURCE_PV=$(kubectl --context "$context" -n "$CLAIM_NAMESPACE" get pvc "$CLAIM_NAME" -o jsonpath='{.spec.volumeName}')
kubectl --context "$context" patch pv "$SOURCE_PV" -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
kubectl --context "$context" -n "$CLAIM_NAMESPACE" scale deployment/"$WORKLOAD" --replicas=0
kubectl --context "$context" -n "$CLAIM_NAMESPACE" rollout status deployment/"$WORKLOAD" --timeout=120s
kubectl --context "$context" -n "$CLAIM_NAMESPACE" delete pvc "$CLAIM_NAME" --wait=true
kubectl --context "$context" delete pv "$SOURCE_PV" --wait=true
kubectl --context "$context" apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: migration-replacement}
spec:
  capacity: {storage: 64Mi}
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: local-rwx-hostpath
  hostPath: {path: /var/lib/local-rwx/migration-adoption, type: Directory}
  nodeAffinity:
    required:
      nodeSelectorTerms:
      - matchExpressions:
        - {key: kubernetes.io/hostname, operator: In, values: [$migration_node]}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: migration-replacement, namespace: $test_ns}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: local-rwx-hostpath
  volumeName: migration-replacement
  resources: {requests: {storage: 64Mi}}
---
apiVersion: v1
kind: Pod
metadata: {name: migration-reader, namespace: $test_ns}
spec:
  containers:
  - name: reader
    image: $tools_image
    imagePullPolicy: IfNotPresent
    command: ["/bin/sh", "-c", "grep -Fx migration-preserved /data/value && sleep 3600"]
    volumeMounts: [{name: data, mountPath: /data}]
  volumes:
  - name: data
    persistentVolumeClaim: {claimName: migration-replacement}
EOF
kubectl --context "$context" -n "$test_ns" wait pod/migration-reader --for=condition=Ready --timeout=180s
[ "$(kubectl --context "$context" -n "$test_ns" get pod migration-reader -o jsonpath='{.spec.nodeName}')" = "$migration_node" ] || fail "adopted hostpath volume scheduled away from its retained data"
kubectl --context "$context" -n "$test_ns" exec migration-reader -- grep -Fx migration-preserved /data/value
pass "documented local-path retain-and-rebind migration preserves data and node affinity"
kubectl --context "$context" -n "$test_ns" delete pod migration-reader --wait=true
kubectl --context "$context" -n "$test_ns" delete pvc migration-replacement --wait=true
kubectl --context "$context" delete pv migration-replacement --wait=true
docker exec "$migration_node" rm -rf /var/lib/local-rwx/migration-adoption

kubectl --context "$context" -n "$test_ns" delete statefulset hostpath --wait=true
kubectl --context "$context" -n "$test_ns" delete pvc -l app=hostpath --wait=true

if [ "$run_dedicated" = "1" ] && ! $dedicated_isolation_ok; then
  fail "experimental dedicated NetworkPolicy isolation did not pass"
fi
printf '\nALL_E2E_CHECKS_PASS\n'
