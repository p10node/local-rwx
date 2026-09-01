#!/usr/bin/env bash
set -uo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
CLUSTER=${CLUSTER:-local-rwx-spike}
NS=local-rwx-spike
RESULTS=${RESULTS:-"$ROOT/.spike-results/$(date -u +%Y%m%dT%H%M%SZ)"}
mkdir -p "$RESULTS"
exec > >(tee "$RESULTS/run.log") 2>&1

failures=0
pass() { printf 'PASS: %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*"; failures=$((failures + 1)); }
die() { fail "$*"; printf 'RESULTS=%s\n' "$RESULTS"; exit 1; }

k() { kubectl --context "kind-$CLUSTER" "$@"; }
pod_for() { k -n "$NS" get pod -l "app=$1" -o jsonpath='{.items[0].metadata.name}'; }
server_pod() { k -n "$NS" get pod -l app.kubernetes.io/name=local-rwx-server -o jsonpath='{.items[0].metadata.name}'; }
rss_kib() { k -n "$NS" exec "$(server_pod)" -- sh -c "sed -n 's/^VmRSS:[[:space:]]*//p' /proc/1/status"; }
with_timeout() {
  local seconds=$1
  shift
  python3 - "$seconds" "$@" <<'PY'
import subprocess, sys
seconds = float(sys.argv[1])
try:
    raise SystemExit(subprocess.run(sys.argv[2:], timeout=seconds).returncode)
except subprocess.TimeoutExpired:
    print(f"command timed out after {seconds:g}s: {' '.join(sys.argv[2:])}", file=sys.stderr)
    raise SystemExit(124)
PY
}

printf '== prerequisites ==\n'
for command in docker kind kubectl python3; do command -v "$command" >/dev/null || die "missing prerequisite: $command"; done
printf 'docker=%s\n' "$(docker version --format '{{.Server.Version}}')"
printf 'kind=%s\n' "$(kind version)"
printf 'kubectl=%s\n' "$(kubectl version --client -o json | python3 -c 'import json,sys; print(json.load(sys.stdin)["clientVersion"]["gitVersion"])')"

printf '\n== build images ==\n'
docker build -t local-rwx-server:spike "$ROOT/build/server" || die 'server image build'
docker build -t local-rwx-tools:spike -f "$ROOT/hack/spike/tools.Dockerfile" "$ROOT/hack/spike" || die 'tools image build'
image_bytes=$(docker image inspect local-rwx-server:spike --format '{{.Size}}')
printf 'SERVER_IMAGE_SIZE_BYTES=%s\n' "$image_bytes"

printf '\n== create kind cluster ==\n'
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  # Unmount NFS clients while the server still exists. Killing kind nodes with hard NFS
  # mounts after the server disappears can wedge the container runtime.
  if k get namespace "$NS" >/dev/null 2>&1; then
    k -n "$NS" delete deployment consumer-a consumer-b --ignore-not-found --wait=true --timeout=90s || true
    k -n "$NS" delete pod dns-probe --ignore-not-found --wait=true --timeout=90s || true
    k -n "$NS" patch deployment local-rwx-server --type=merge -p='{"metadata":{"finalizers":[]}}' >/dev/null 2>&1 || true
    k -n "$NS" patch service local-rwx-server --type=merge -p='{"metadata":{"finalizers":[]}}' >/dev/null 2>&1 || true
    k delete namespace "$NS" --ignore-not-found --wait=true --timeout=90s || true
  fi
  kind delete cluster --name "$CLUSTER" || die 'delete pre-existing kind cluster'
fi
kind create cluster --name "$CLUSTER" --config "$ROOT/hack/spike/kind.yaml" || die 'kind cluster creation'
kind load docker-image --name "$CLUSTER" local-rwx-server:spike local-rwx-tools:spike || die 'load images into kind'
k get nodes -o wide

printf '\n== service and static PV ==\n'
k apply -f "$ROOT/hack/spike/service.yaml" || die 'apply namespace and Service'
cluster_ip=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.spec.clusterIP}')
[ -n "$cluster_ip" ] || die 'Service has no ClusterIP'
sed "s/__CLUSTER_IP__/$cluster_ip/g" "$ROOT/hack/spike/volume.yaml" > "$RESULTS/volume.rendered.yaml"
k apply -f "$RESULTS/volume.rendered.yaml" || die 'apply PV and PVC'
pv_uid=$(k get pv local-rwx-spike -o jsonpath='{.metadata.uid}')
printf 'SERVICE_CLUSTER_IP=%s\nPV_UID=%s\n' "$cluster_ip" "$pv_uid"
cp "$ROOT/hack/spike/server.yaml" "$RESULTS/server.rendered.yaml"

printf '\n== Pod Security compatibility probe ==\n'
baseline_output=$(k apply -f "$RESULTS/server.rendered.yaml" 2>&1)
baseline_rc=$?
printf '%s\n' "$baseline_output" | tee "$RESULTS/baseline-admission.txt"
sleep 5
k -n "$NS" get events --field-selector reason=FailedCreate > "$RESULTS/baseline-events.txt" 2>&1 || true
if grep -Eq 'violates PodSecurity.*capabilities' "$RESULTS/baseline-events.txt" \
  && grep -Eq 'violates PodSecurity.*hostPath' "$RESULTS/baseline-events.txt"; then
  pass 'baseline admission rejects required capabilities and hostPath (plan conflict reproduced)'
else
  fail "expected baseline admission to reject server pods (apply_rc=$baseline_rc)"
fi
# Continue the data-path experiment under an explicit spike-only admission override.
k label namespace "$NS" pod-security.kubernetes.io/enforce=privileged --overwrite
k label namespace "$NS" pod-security.kubernetes.io/warn=baseline pod-security.kubernetes.io/audit=baseline --overwrite
k apply -f "$RESULTS/server.rendered.yaml" || die 'apply server under spike-only privileged admission override'
k -n "$NS" rollout status deployment/local-rwx-server --timeout=180s || { k -n "$NS" describe pods; k -n "$NS" logs -l app.kubernetes.io/name=local-rwx-server; die 'server rollout'; }
k -n "$NS" logs "$(server_pod)" | tee "$RESULTS/server-startup.log"
shared_fsid=$(docker exec "${CLUSTER}-worker" cat /var/lib/local-rwx/.local-rwx/shared-export-fsid)
printf 'PERSISTED_SHARED_EXPORT_FSID=%s\n' "$shared_fsid"

printf '\n== consumers and shared IO ==\n'
k apply -f "$ROOT/hack/spike/consumers.yaml" || die 'apply consumers'
k -n "$NS" rollout status deployment/consumer-a --timeout=180s || die 'consumer A rollout'
k -n "$NS" rollout status deployment/consumer-b --timeout=180s || die 'consumer B rollout'
k -n "$NS" wait pod/hostpath-data-node pod/hostpath-remote-node --for=condition=Ready --timeout=180s || die 'hostPath fio pods ready'
a=$(pod_for consumer-a); b=$(pod_for consumer-b)
node_a=$(k -n "$NS" get pod "$a" -o jsonpath='{.spec.nodeName}')
node_b=$(k -n "$NS" get pod "$b" -o jsonpath='{.spec.nodeName}')
printf 'CONSUMER_A=%s node=%s\nCONSUMER_B=%s node=%s\n' "$a" "$node_a" "$b" "$node_b"
if [ "$node_a" != "$node_b" ]; then pass 'consumers scheduled on different nodes'; else fail 'consumers are on the same node'; fi
message="cross-node-$(date +%s)"
with_timeout 120 kubectl --context "kind-$CLUSTER" -n "$NS" exec "$a" -- sh -c "printf '%s\\n' '$message' > /shared/rwx.txt && sync" || fail 'consumer A write'
readback=$(with_timeout 120 kubectl --context "kind-$CLUSTER" -n "$NS" exec "$b" -- cat /shared/rwx.txt 2>&1)
[ "$readback" = "$message" ] && pass 'consumer A writes and consumer B reads the same RWX PVC' || fail "cross-node read mismatch: $readback"

printf '\n== cross-node NFSv4 locking ==\n'
rm -f "$RESULTS/lock-a.done"
k -n "$NS" exec "$a" -- sh -c "exec 9>/shared/lock; flock -x 9; echo held > /shared/lock-state; sleep 8; echo released > /shared/lock-state" >"$RESULTS/lock-a.out" 2>&1 &
lock_pid=$!
for _ in $(seq 1 30); do
  state=$(k -n "$NS" exec "$b" -- cat /shared/lock-state 2>/dev/null || true)
  [ "$state" = held ] && break
  sleep 1
done
lock_start=$(date +%s)
k -n "$NS" exec "$b" -- sh -c "exec 8>/shared/lock; flock -x 8; cat /shared/lock-state" > "$RESULTS/lock-b.out" 2>&1
lock_rc=$?
lock_elapsed=$(( $(date +%s) - lock_start ))
wait "$lock_pid"; lock_a_rc=$?
printf 'LOCK_SECOND_WAITER_SECONDS=%s\n' "$lock_elapsed"
if [ "$lock_a_rc" -eq 0 ] && [ "$lock_rc" -eq 0 ] && [ "$lock_elapsed" -ge 4 ] && grep -q released "$RESULTS/lock-b.out"; then
  pass 'flock is coordinated across nodes and second client blocks until release'
else
  fail "flock evidence invalid (a=$lock_a_rc b=$lock_rc elapsed=$lock_elapsed)"
fi

printf '\n== server pod restart / stable fsid ==\n'
a_uid_before=$(k -n "$NS" get pod "$a" -o jsonpath='{.metadata.uid}')
b_uid_before=$(k -n "$NS" get pod "$b" -o jsonpath='{.metadata.uid}')
a_restarts_before=$(k -n "$NS" get pod "$a" -o jsonpath='{.status.containerStatuses[0].restartCount}')
b_restarts_before=$(k -n "$NS" get pod "$b" -o jsonpath='{.status.containerStatuses[0].restartCount}')
old_server=$(server_pod)
k -n "$NS" delete pod "$old_server" --wait=false
k -n "$NS" wait pod "$old_server" --for=delete --timeout=90s || fail 'old server pod deleted'
k -n "$NS" rollout status deployment/local-rwx-server --timeout=180s || fail 'server returns after pod kill'
new_server=$(server_pod)
shared_fsid_after_restart=$(docker exec "${CLUSTER}-worker" cat /var/lib/local-rwx/.local-rwx/shared-export-fsid)
restart_read=$(with_timeout 120 kubectl --context "kind-$CLUSTER" -n "$NS" exec "$b" -- cat /shared/rwx.txt 2>&1); restart_rc=$?
printf '%s\n' "$restart_read" | tee "$RESULTS/post-restart-read.txt"
k -n "$NS" exec "$a" -- sh -c "echo after-pod-restart >> /shared/rwx.txt && sync" >"$RESULTS/post-restart-write.txt" 2>&1; restart_write_rc=$?
a_uid_after=$(k -n "$NS" get pod "$a" -o jsonpath='{.metadata.uid}')
b_uid_after=$(k -n "$NS" get pod "$b" -o jsonpath='{.metadata.uid}')
a_restarts_after=$(k -n "$NS" get pod "$a" -o jsonpath='{.status.containerStatuses[0].restartCount}')
b_restarts_after=$(k -n "$NS" get pod "$b" -o jsonpath='{.status.containerStatuses[0].restartCount}')
k -n "$NS" logs "$a" > "$RESULTS/consumer-a.log" 2>&1 || true
k -n "$NS" logs "$b" > "$RESULTS/consumer-b.log" 2>&1 || true
if [ "$restart_rc" -eq 0 ] && [ "$restart_write_rc" -eq 0 ] && [ "$restart_read" = "$message" ] \
  && [ "$a_uid_before:$a_restarts_before" = "$a_uid_after:$a_restarts_after" ] \
  && [ "$b_uid_before:$b_restarts_before" = "$b_uid_after:$b_restarts_after" ] \
  && [ "$shared_fsid" = "$shared_fsid_after_restart" ] \
  && ! grep -Eqi 'ESTALE|stale file handle' "$RESULTS/consumer-a.log" "$RESULTS/consumer-b.log" "$RESULTS/post-restart-read.txt" "$RESULTS/post-restart-write.txt"; then
  pass "server pod restart preserves mounted clients without consumer restart or ESTALE ($old_server -> $new_server)"
else
  fail 'restart gate: IO, consumer identity/restarts, or ESTALE check failed'
fi

printf '\n== ClusterIP and DNS host-netns behavior ==\n'
# The two successful kubelet-managed mounts above prove the Service ClusterIP is reachable
# from each kind node's host namespace. Probe the DNS alternative as a separate PV.
cat > "$RESULTS/dns-probe.yaml" <<'YAML'
apiVersion: v1
kind: PersistentVolume
metadata: {name: local-rwx-dns-probe}
spec:
  capacity: {storage: 1Gi}
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: local-rwx-dns-probe
  mountOptions: ["vers=4.1", "proto=tcp", "port=2049"]
  nfs:
    server: local-rwx-server.local-rwx-spike.svc.cluster.local
    path: /export/shared
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: dns-probe, namespace: local-rwx-spike}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: local-rwx-dns-probe
  volumeName: local-rwx-dns-probe
  resources: {requests: {storage: 1Gi}}
---
apiVersion: v1
kind: Pod
metadata: {name: dns-probe, namespace: local-rwx-spike}
spec:
  nodeSelector: {kubernetes.io/hostname: local-rwx-spike-worker2}
  restartPolicy: Never
  containers:
    - name: probe
      image: local-rwx-tools:spike
      imagePullPolicy: Never
      command: ["sh", "-c", "cat /dns/rwx.txt"]
      volumeMounts: [{name: dns, mountPath: /dns}]
  volumes:
    - name: dns
      persistentVolumeClaim: {claimName: dns-probe}
YAML
k apply -f "$RESULTS/dns-probe.yaml"
sleep 5
docker exec "${CLUSTER}-worker2" getent hosts local-rwx-server.local-rwx-spike.svc.cluster.local \
  > "$RESULTS/dns-host-getent.txt" 2>&1
dns_getent_rc=$?
k -n "$NS" describe pod dns-probe > "$RESULTS/dns-probe.describe.txt" 2>&1 || true
dns_phase=$(k -n "$NS" get pod dns-probe -o jsonpath='{.status.phase}' 2>/dev/null || true)
printf 'DNS_HOST_GETENT_RC=%s DNS_PROBE_PHASE=%s\n' "$dns_getent_rc" "$dns_phase"
if [ "$dns_getent_rc" -ne 0 ]; then
  pass "ClusterIP mounts succeed; Service DNS is not resolvable in the kind node host namespace (getent_rc=$dns_getent_rc)"
else
  fail "Service DNS unexpectedly resolved in the kind node host namespace (phase=$dns_phase)"
fi
k delete -f "$RESULTS/dns-probe.yaml" --wait=false >/dev/null 2>&1 || true

printf '\n== Deployment deletion/recreation, Service untouched ==\n'
service_uid_before=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.metadata.uid}')
k -n "$NS" delete deployment local-rwx-server --wait=false
sleep 2
if k -n "$NS" get deployment local-rwx-server -o jsonpath='{.metadata.deletionTimestamp}' | grep -q .; then
  pass 'Deployment finalizer blocks unapproved server deletion'
else
  fail 'Deployment finalizer did not hold deletion'
fi
k -n "$NS" patch deployment local-rwx-server --type=json -p='[{"op":"remove","path":"/metadata/finalizers"}]'
k -n "$NS" wait deployment/local-rwx-server --for=delete --timeout=90s || fail 'finalized Deployment deletion'
k apply -f "$RESULTS/server.rendered.yaml" || fail 'recreate server Deployment'
k -n "$NS" rollout status deployment/local-rwx-server --timeout=180s || fail 'recreated server rollout'
service_uid_after=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.metadata.uid}')
shared_fsid_after_recreate=$(docker exec "${CLUSTER}-worker" cat /var/lib/local-rwx/.local-rwx/shared-export-fsid)
persisted=$(with_timeout 120 kubectl --context "kind-$CLUSTER" -n "$NS" exec "$b" -- cat /shared/rwx.txt 2>&1); persisted_rc=$?
if [ "$persisted_rc" -eq 0 ] && [ "$service_uid_before" = "$service_uid_after" ] && printf '%s' "$persisted" | grep -q "$message"; then
  if [ "$shared_fsid" = "$shared_fsid_after_recreate" ]; then
    pass 'data and persisted shared-export FSID survive Deployment recreation while Service UID and ClusterIP stay unchanged'
  else
    fail 'persisted shared-export FSID changed across Deployment recreation'
  fi
else
  fail 'Deployment recreation persistence check'
fi

printf '\n== RSS and fio 4k latency measurements (kind only) ==\n'
idle_rss=$(rss_kib)
printf 'GANESHA_IDLE_RSS=%s\n' "$idle_rss"
# Run one load while sampling the actual ganesha process RSS.
k -n "$NS" exec "$b" -- fio --name=rss-load --filename=/shared/rss-load.bin --rw=randwrite --bs=4k --size=64m --time_based=1 --runtime=15 --iodepth=1 --direct=1 --output-format=json > "$RESULTS/rss-load.json" 2>&1 &
fio_pid=$!
sleep 5
load_rss=$(rss_kib)
wait "$fio_pid"; fio_rss_rc=$?
printf 'GANESHA_4K_LOAD_RSS=%s\n' "$load_rss"
[ "$fio_rss_rc" -eq 0 ] || fail 'fio RSS load failed'

fio_one() {
  local pod=$1 path=$2 placement=$3 rw=$4 out
  out="$RESULTS/fio-${placement}-${rw}.json"
  k -n "$NS" exec "$pod" -- fio --name="$placement-$rw" --filename="$path/fio-$rw.bin" \
    --rw="$rw" --bs=4k --size=64m --time_based=1 --runtime=15 --iodepth=1 --direct=1 \
    --lat_percentiles=1 --percentile_list=50:95:99 --output-format=json > "$out" 2>&1
  local rc=$?
  if [ "$rc" -ne 0 ]; then fail "fio $placement $rw"; return; fi
  python3 - "$out" "$placement" "$rw" <<'PY'
import json, sys
p, placement, rw = sys.argv[1:]
data=json.load(open(p))
job=data["jobs"][0]
section=job["read" if rw=="randread" else "write"]
lat=section.get("clat_ns", section.get("lat_ns", {}))
pct=lat.get("percentile", {})
def pick(n):
    for k,v in pct.items():
        if abs(float(k)-n)<0.001: return v
    return None
print(f"FIO placement={placement} rw={rw} unit=ns p50={pick(50)} p95={pick(95)} p99={pick(99)}")
PY
}

fio_one "$a" /shared nfs-data-node randread
fio_one "$a" /shared nfs-data-node randwrite
fio_one "$b" /shared nfs-remote-node randread
fio_one "$b" /shared nfs-remote-node randwrite
fio_one hostpath-data-node /ceiling hostpath-data-node randread
fio_one hostpath-data-node /ceiling hostpath-data-node randwrite
fio_one hostpath-remote-node /ceiling hostpath-remote-node randread
fio_one hostpath-remote-node /ceiling hostpath-remote-node randwrite

printf '\n== Service deletion protection ==\n'
service_uid_before_delete=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.metadata.uid}')
service_ip_before_delete=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.spec.clusterIP}')
k -n "$NS" delete service local-rwx-server --wait=false
sleep 2
service_uid_held=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.metadata.uid}' 2>/dev/null || true)
service_ip_held=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)
service_deleting=$(k -n "$NS" get service local-rwx-server -o jsonpath='{.metadata.deletionTimestamp}' 2>/dev/null || true)
if [ -n "$service_deleting" ] && [ "$service_uid_before_delete" = "$service_uid_held" ] \
  && [ "$service_ip_before_delete" = "$service_ip_held" ]; then
  pass 'Service finalizer holds deletion with the load-bearing UID and ClusterIP unchanged'
else
  fail 'Service finalizer did not preserve the Service UID and ClusterIP during deletion'
fi

printf '\n== final state ==\n'
k get pv local-rwx-spike -o wide
k -n "$NS" get pods -o wide
printf 'RESULTS=%s\n' "$RESULTS"
if [ "$failures" -eq 0 ]; then
  printf 'ALL_CHECKS_PASS\n'
  exit 0
fi
printf 'CHECK_FAILURES=%s\n' "$failures"
exit 1
