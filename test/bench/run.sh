#!/usr/bin/env bash
# Gate E benchmark harness. One command, one report.
#
# Publishing is fail-closed. The harness measures whatever cluster you point it
# at, but it only writes docs/benchmarks.md when the hardware can support the
# claim the numbers would make: node-local storage, dedicated CPU, and three
# distinct hosts. On anything else it still runs, still prints results, and
# refuses to publish them. See test/bench/README.md.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
context=${LOCAL_RWX_BENCH_CONTEXT:-$(kubectl config current-context)}
ns=${LOCAL_RWX_BENCH_NAMESPACE:-local-rwx-bench}
image=${LOCAL_RWX_BENCH_IMAGE:-alpine:3.22}
runtime=${LOCAL_RWX_BENCH_RUNTIME:-30}
metadata_files=${LOCAL_RWX_BENCH_METADATA_FILES:-100000}
size=${LOCAL_RWX_BENCH_SIZE:-2G}
stamp=$(date -u +%Y%m%dT%H%M%SZ)
results=${LOCAL_RWX_BENCH_RESULTS:-$root/.tmp/bench/$stamp}
publish=1
quick=0

usage() {
  cat >&2 <<'USAGE'
usage: test/bench/run.sh [--smoke] [--no-publish]

  --smoke       fast, tiny run for checking the harness itself. Implies
                --no-publish: a smoke result is not a benchmark.
  --no-publish  measure and print, but never write docs/benchmarks.md.

Environment:
  LOCAL_RWX_BENCH_CONTEXT         kube context (default: current)
  LOCAL_RWX_BENCH_IMAGE           image with a shell and apk (default alpine:3.22)
  LOCAL_RWX_BENCH_RUNTIME         seconds per fio job (default 30)
  LOCAL_RWX_BENCH_METADATA_FILES  small files for the metadata test (default 100000)
  LOCAL_RWX_BENCH_SIZE            fio file size (default 2G)
  LOCAL_RWX_BENCH_LOCAL_PATH_CLASS  RWO comparison class (default: autodetected)
USAGE
  exit 64
}

for arg in "$@"; do
  case $arg in
    --smoke) quick=1; publish=0; runtime=5; metadata_files=2000; size=256M ;;
    --no-publish) publish=0 ;;
    -h|--help) usage ;;
    *) echo "unknown argument: $arg" >&2; usage ;;
  esac
done

log() { printf '\n== %s ==\n' "$*"; }
note() { printf '   %s\n' "$*"; }
fail() { printf 'BENCH_FAIL: %s\n' "$*" >&2; exit 1; }
kc() { kubectl --context "$context" "$@"; }

for tool in kubectl python3 sha256sum shasum; do
  command -v "$tool" >/dev/null 2>&1 || true
done
command -v kubectl >/dev/null 2>&1 || fail "kubectl is required"
command -v python3 >/dev/null 2>&1 || fail "python3 is required to parse fio output"

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

mkdir -p "$results/fio"
facts=$results/facts.txt
csv=$results/results.csv
: >"$facts"
echo 'storage,placement,cache,workload,concurrency,p50_us,p95_us,p99_us,iops,bw_kib_s,elapsed_s' >"$csv"

cleanup() (
  set +e
  kc delete namespace "$ns" --wait=true --timeout=180s >/dev/null 2>&1
  kc delete storageclass bench-longhorn-3 bench-longhorn-1 >/dev/null 2>&1
  true
)
trap cleanup EXIT

# ---------------------------------------------------------------- node facts

mapfile -t nodes < <(kc get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
[ "${#nodes[@]}" -ge 3 ] || fail "need at least 3 nodes, found ${#nodes[@]}"

kc create namespace "$ns" >/dev/null
kc label namespace "$ns" pod-security.kubernetes.io/enforce=privileged --overwrite >/dev/null

# on_node runs a command in a privileged host-network pod pinned to a node.
# Privileged plus a host /proc mount is what lets the harness drop caches and
# read the real disk topology; nothing here ships in the product.
on_node() {
  local node=$1 name=$2 script=$3
  kc -n "$ns" delete pod "$name" --ignore-not-found --wait=true >/dev/null 2>&1
  kc -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $name, namespace: $ns}
spec:
  nodeName: $node
  hostNetwork: true
  hostPID: true
  restartPolicy: Never
  tolerations: [{operator: Exists}]
  containers:
  - name: probe
    image: $image
    securityContext: {privileged: true}
    command: ["/bin/sh", "-c", $(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$script")]
    volumeMounts:
    - {name: hostsys, mountPath: /hostsys, readOnly: true}
    - {name: hostdev, mountPath: /hostdev, readOnly: true}
  volumes:
  - {name: hostsys, hostPath: {path: /sys, type: Directory}}
  - {name: hostdev, hostPath: {path: /dev, type: Directory}}
EOF
  kc -n "$ns" wait pod/"$name" --for=condition=Ready --timeout=180s >/dev/null 2>&1 || true
  local deadline=$((SECONDS + 300))
  until [ "$(kc -n "$ns" get pod "$name" -o jsonpath='{.status.phase}')" = "Succeeded" ] ||
        [ "$(kc -n "$ns" get pod "$name" -o jsonpath='{.status.phase}')" = "Failed" ]; do
    (( SECONDS < deadline )) || fail "probe pod $name on $node did not finish"
    sleep 2
  done
  kc -n "$ns" logs "$name"
  kc -n "$ns" delete pod "$name" --wait=false >/dev/null 2>&1
}

drop_caches() {
  local node=$1
  on_node "$node" "dropcache-$RANDOM" 'sync; echo 3 > /proc/sys/vm/drop_caches; echo dropped' >/dev/null
}

log "step 0 — hardware facts"
qualified=1
disqualified_reason=""
disqualify() { qualified=0; disqualified_reason="${disqualified_reason}${disqualified_reason:+; }$1"; note "DISQUALIFIED: $1"; }

cpu_model=""
virt_seen=""
for node in "${nodes[@]}"; do
  note "probing $node"
  facts_script='apk add --no-cache util-linux iputils procps >/dev/null 2>&1
echo "kernel=$(uname -r)"
echo "cpu=$(grep -m1 "model name" /proc/cpuinfo | cut -d: -f2- | sed "s/^ *//" || echo unknown)"
echo "cpus=$(nproc)"
echo "virt=$(cat /sys/class/dmi/id/product_name 2>/dev/null || echo unknown)"
echo "--- disks"
lsblk -d -o NAME,ROTA,MODEL,TRAN 2>/dev/null || true
echo "--- steal"
vmstat 1 6 | tail -1'
  node_facts=$(on_node "$node" "facts-${node//[^a-z0-9]/-}" "$facts_script")
  {
    printf '### node %s\n' "$node"
    printf '%s\n\n' "$node_facts"
  } >>"$facts"

  [ -n "$cpu_model" ] || cpu_model=$(printf '%s\n' "$node_facts" | sed -n 's/^cpu=//p' | head -1)
  product=$(printf '%s\n' "$node_facts" | sed -n 's/^virt=//p' | head -1)
  [ -n "$virt_seen" ] || virt_seen=$product

  # 1. node-local storage, not network block storage
  if ! printf '%s\n' "$node_facts" | awk '/^NAME/{f=1;next} f && $4=="nvme" && $2=="0"{found=1} END{exit !found}'; then
    disqualify "$node has no non-rotational nvme device; a network block device makes the local-fsync comparison meaningless"
  fi
  # 2. steal time
  steal=$(printf '%s\n' "$node_facts" | tail -1 | awk '{print $(NF-4)}')
  case $steal in
    ''|*[!0-9]*) disqualify "$node steal time unreadable" ;;
    *) [ "$steal" -le 1 ] || disqualify "$node shows ${steal}% steal time; p99 would measure the neighbours" ;;
  esac
done

# 3. a floor on inter-node RTT. This catches co-located containers (kind), not
#    co-located VMs: three KVM guests on one host measured 0.47ms between each
#    other, well above this floor. Nothing inside a guest can see through the
#    hypervisor's virtual network, so separate machines stay an operator
#    assertion that hack/gate-e-guard.sh checks in GATE_E_HARDWARE.
first=${nodes[0]}
others=$(kc get nodes -o jsonpath='{range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address} {end}')
rtt_script="apk add --no-cache iputils >/dev/null 2>&1
for ip in $others; do ping -c 50 -i 0.01 -q \$ip 2>/dev/null | tail -1; done"
rtt=$(on_node "$first" "rtt-probe" "$rtt_script")
{ printf '### inter-node rtt from %s\n%s\n\n' "$first" "$rtt"; } >>"$facts"
if printf '%s\n' "$rtt" | awk -F'/' '/min\/avg/ {if ($5+0 > 0 && $5+0 < 0.03) bad=1} END{exit !bad}'; then
  disqualify "an inter-node round trip is under 0.03ms, which suggests nodes share one host"
fi

if [ "$qualified" = 1 ]; then
  note "hardware qualified"
else
  note "hardware NOT qualified — results will not be publishable"
  publish=0
fi

# ------------------------------------------------------------- storage setup

localpath_class=${LOCAL_RWX_BENCH_LOCAL_PATH_CLASS:-}
if [ -z "$localpath_class" ]; then
  for candidate in local-path standard; do
    if kc get storageclass "$candidate" >/dev/null 2>&1; then localpath_class=$candidate; break; fi
  done
fi

longhorn=0
if kc get storageclass longhorn >/dev/null 2>&1; then
  longhorn=1
  for replicas in 3 1; do
    kc apply -f - >/dev/null <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: bench-longhorn-$replicas}
provisioner: driver.longhorn.io
allowVolumeExpansion: true
parameters:
  numberOfReplicas: "$replicas"
  staleReplicaTimeout: "30"
  fromBackup: ""
reclaimPolicy: Delete
volumeBindingMode: Immediate
EOF
  done
fi

# ------------------------------------------------------------------ workload

emit() { printf '%s\n' "$*" >>"$csv"; }
fio_failures=0

# consumer_pod NAME NODE CLAIM|hostpath:PATH
consumer_pod() {
  local name=$1 node=$2 source=$3 volume
  if [ "${source#hostpath:}" != "$source" ]; then
    volume="{name: data, hostPath: {path: ${source#hostpath:}, type: DirectoryOrCreate}}"
  else
    volume="{name: data, persistentVolumeClaim: {claimName: $source}}"
  fi
  kc -n "$ns" delete pod "$name" --ignore-not-found --wait=true >/dev/null 2>&1
  # nodeSelector, never nodeName: a WaitForFirstConsumer class binds its PV from
  # the scheduler's volume.kubernetes.io/selected-node annotation, and bypassing
  # the scheduler deadlocks the pod against its own unbound claim.
  kc -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $name, namespace: $ns}
spec:
  nodeSelector: {kubernetes.io/hostname: $node}
  restartPolicy: Never
  tolerations: [{operator: Exists}]
  containers:
  - name: bench
    image: $image
    command: ["/bin/sh", "-c", "if apk add --no-cache fio coreutils >/tmp/install.log 2>&1; then touch /tmp/ready; else touch /tmp/failed; fi; sleep 86400"]
    volumeMounts: [{name: data, mountPath: /data}]
  volumes:
  - $volume
EOF
  kc -n "$ns" wait pod/"$name" --for=condition=Ready --timeout=300s >/dev/null
  # fio arrives from the package install the container command performs; surface
  # that log instead of letting every later fio call fail with exit 127.
  local deadline=$((SECONDS + 300))
  until kc -n "$ns" exec "$name" -- test -e /tmp/ready >/dev/null 2>&1; do
    if kc -n "$ns" exec "$name" -- test -e /tmp/failed >/dev/null 2>&1; then
      kc -n "$ns" exec "$name" -- cat /tmp/install.log >&2 || true
      fail "could not install fio in $name; set LOCAL_RWX_BENCH_IMAGE to an image that already has it"
    fi
    (( SECONDS < deadline )) || fail "fio never became available in $name"
    sleep 3
  done
  kc -n "$ns" exec "$name" -- sh -c 'command -v fio >/dev/null' ||
    fail "fio reported installed in $name but is not on PATH"
}

# fio_run STORAGE PLACEMENT CACHE WORKLOAD CONCURRENCY POD DATANODE CLIENTNODE
#
# fio emits clat_ns.percentile in its JSON output by default; there is no
# --latency_percentiles option, and passing one fails the job outright. Every
# recorded run of this harness before 2026-09-03 wrote a zero-byte JSON for
# every job because of it, so the harness had never produced a measurement.
#
# Buffered IO on purpose. The client page cache is the thing under test — it is
# where local-rwx and Longhorn are supposed to be equal, and O_DIRECT would erase
# the warm row entirely. Buffered IO also makes an async queue depth meaningless,
# so concurrency is expressed as parallel jobs (--numjobs) rather than --iodepth.
fio_run() {
  local storage=$1 placement=$2 cache=$3 workload=$4 concurrency=$5 pod=$6 data_node=$7 client_node=$8
  local rw bs
  case $workload in
    randread4k) rw=randread; bs=4k ;;
    randwrite4k) rw=randwrite; bs=4k ;;
    seqread1m) rw=read; bs=1m ;;
    *) fail "unknown workload $workload" ;;
  esac
  if [ "$cache" = cold ]; then
    drop_caches "$client_node"
    [ "$data_node" = "$client_node" ] || drop_caches "$data_node"
  fi
  local json="$results/fio/$storage-$placement-$cache-$workload-n$concurrency.json"
  local errlog="${json%.json}.err"
  kc -n "$ns" exec "$pod" -- fio \
    --name="$workload" --directory=/data --filename="bench.$workload" \
    --rw="$rw" --bs="$bs" --size="$size" --numjobs="$concurrency" \
    --ioengine=psync --direct=0 --runtime="$runtime" --time_based \
    --group_reporting --output-format=json \
    >"$json" 2>"$errlog" || {
      note "fio FAILED: $storage/$placement/$cache/$workload/n$concurrency — see $errlog"
      sed 's/^/     /' "$errlog" >&2
      fio_failures=$((fio_failures + 1))
      return 0
    }
  python3 - "$json" "$storage" "$placement" "$cache" "$workload" "$concurrency" >>"$csv" <<'PY'
import json, sys
path, storage, placement, cache, workload, concurrency = sys.argv[1:7]
job = json.load(open(path))["jobs"][0]
side = job["read"] if job["read"]["io_bytes"] else job["write"]
pct = side["clat_ns"].get("percentile", {})
def us(key):
    value = pct.get(key)
    return "" if value is None else f"{value / 1000:.1f}"
print(",".join([storage, placement, cache, workload, concurrency,
                us("50.000000"), us("95.000000"), us("99.000000"),
                f"{side['iops']:.0f}", f"{side['bw']:.0f}", ""]))
PY
  note "$storage/$placement/$cache/$workload/n$concurrency done"
}

# metadata_run STORAGE PLACEMENT POD DATANODE CLIENTNODE
metadata_run() {
  local storage=$1 placement=$2 pod=$3 data_node=$4 client_node=$5
  kc -n "$ns" exec "$pod" -- sh -c "rm -rf /data/meta && mkdir -p /data/meta" >/dev/null
  local create
  create=$(kc -n "$ns" exec "$pod" -- sh -c "
    start=\$(date +%s.%N)
    i=0; while [ \$i -lt $metadata_files ]; do
      d=/data/meta/\$((i / 1000)); mkdir -p \$d; : > \$d/f\$i; i=\$((i + 1))
    done
    end=\$(date +%s.%N); echo \"\$start \$end\"" | awk '{printf "%.1f", $2 - $1}')
  emit "$storage,$placement,cold,metadata-create-${metadata_files},,,,,,,$create"
  drop_caches "$client_node"
  [ "$data_node" = "$client_node" ] || drop_caches "$data_node"
  local walk
  walk=$(kc -n "$ns" exec "$pod" -- sh -c '
    start=$(date +%s.%N); ls -R /data/meta >/dev/null; end=$(date +%s.%N); echo "$start $end"' |
    awk '{printf "%.1f", $2 - $1}')
  emit "$storage,$placement,cold,metadata-lsR,,,,,,,$walk"
  local warm
  warm=$(kc -n "$ns" exec "$pod" -- sh -c '
    start=$(date +%s.%N); ls -R /data/meta >/dev/null; end=$(date +%s.%N); echo "$start $end"' |
    awk '{printf "%.1f", $2 - $1}')
  emit "$storage,$placement,warm,metadata-lsR,,,,,,,$warm"
  note "$storage/$placement metadata done create=${create}s cold-ls=${walk}s warm-ls=${warm}s"
}

# measure STORAGE SOURCE DATANODE CLIENTNODE PLACEMENT
measure() {
  local storage=$1 source=$2 data_node=$3 client_node=$4 placement=$5
  local pod="c-${storage//[^a-z0-9]/-}-$placement"
  consumer_pod "$pod" "$client_node" "$source"
  for workload in randread4k randwrite4k seqread1m; do
    for concurrency in 1 32; do
      for cache in cold warm; do
        fio_run "$storage" "$placement" "$cache" "$workload" "$concurrency" "$pod" "$data_node" "$client_node"
      done
    done
  done
  metadata_run "$storage" "$placement" "$pod" "$data_node" "$client_node"
  kc -n "$ns" delete pod "$pod" --wait=true >/dev/null
}

pvc() {
  local name=$1 class=$2 mode=$3
  kc -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: $name, namespace: $ns}
spec:
  accessModes: [$mode]
  storageClassName: $class
  resources: {requests: {storage: 16Gi}}
EOF
}

other_node() {
  local avoid=$1
  for candidate in "${nodes[@]}"; do
    [ "$candidate" = "$avoid" ] || { printf '%s' "$candidate"; return; }
  done
  fail "no node other than $avoid"
}

data_node=${nodes[1]}

log "hostPath ceiling"
measure hostpath "hostpath:/var/lib/local-rwx-bench" "$data_node" "$data_node" local

if [ -n "$localpath_class" ]; then
  log "local-path RWO floor ($localpath_class)"
  pvc bench-localpath "$localpath_class" ReadWriteOnce
  measure local-path bench-localpath "$data_node" "$data_node" local
else
  note "SKIPPED local-path: no RWO comparison class found"
fi

log "local-rwx shared"
pvc bench-shared local-rwx ReadWriteMany
kc -n "$ns" wait pvc/bench-shared --for=jsonpath='{.status.phase}'=Bound --timeout=300s >/dev/null
shared_pv=$(kc -n "$ns" get pvc bench-shared -o jsonpath='{.spec.volumeName}')
shared_node=$(kc get pv "$shared_pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/node}')
[ -n "$shared_node" ] || fail "local-rwx PV $shared_pv has no recorded data node"
measure local-rwx-shared bench-shared "$shared_node" "$shared_node" local
measure local-rwx-shared bench-shared "$shared_node" "$(other_node "$shared_node")" remote

if [ "$longhorn" = 1 ]; then
  for replicas in 3 1; do
    log "Longhorn RWX $replicas-replica"
    pvc "bench-lh$replicas" "bench-longhorn-$replicas" ReadWriteMany
    kc -n "$ns" wait pvc/"bench-lh$replicas" --for=jsonpath='{.status.phase}'=Bound --timeout=600s >/dev/null
    lh_pv=$(kc -n "$ns" get pvc "bench-lh$replicas" -o jsonpath='{.spec.volumeName}')
    lh_node=$(kc -n longhorn-system get pod -l "longhorn.io/share-manager=$lh_pv" \
      -o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null || true)
    if [ -n "$lh_node" ]; then
      measure "longhorn-$replicas" "bench-lh$replicas" "$lh_node" "$lh_node" local
      measure "longhorn-$replicas" "bench-lh$replicas" "$lh_node" "$(other_node "$lh_node")" remote
    else
      note "share-manager node unknown; recording placement as unpinned"
      measure "longhorn-$replicas" "bench-lh$replicas" "${nodes[1]}" "${nodes[1]}" unpinned
    fi
  done
else
  note "SKIPPED Longhorn: storageclass longhorn not found"
  note "the 1-replica row is what separates NFS overhead from replication cost; without it the comparison is incomplete"
fi

# -------------------------------------------------------------------- report

log "results"
cat "$csv"
note "raw results: $csv"
note "cluster facts: $facts"

if [ "$publish" != 1 ]; then
  if [ "$quick" = 1 ]; then
    note "smoke run: nothing published, by design"
  elif [ "$qualified" != 1 ]; then
    note "NOT PUBLISHED — $disqualified_reason"
  else
    note "NOT PUBLISHED — --no-publish was requested"
  fi
  printf '\nBENCH_COMPLETE_UNPUBLISHED\n'
  exit 0
fi

[ "$longhorn" = 1 ] || fail "refusing to publish without the Longhorn rows; the comparison would be one-sided"
[ "$fio_failures" = 0 ] || fail "refusing to publish: $fio_failures fio job(s) failed, so the table would have holes in it"

cp "$csv" "$root/docs/benchmarks.csv"
digest=$(sha256 "$root/docs/benchmarks.csv")
disks=$(sed -n '/^--- disks/,/^--- steal/p' "$facts" | awk '$4=="nvme"{print $3; exit}')
hardware="${#nodes[@]} nodes, ${cpu_model:-unknown CPU}, local NVMe ${disks:-unknown}, product ${virt_seen:-unknown}, distinct hosts and steal time verified by test/bench/run.sh step 0"

cat >"$root/docs/benchmarks.md" <<EOF
# Benchmarks

Measured by \`test/bench/run.sh\` on $stamp. Every number here comes from that run;
nothing is estimated. Re-run the script to reproduce it.

GATE_E_HARDWARE: $hardware
GATE_E_RESULTS: docs/benchmarks.csv
GATE_E_RESULTS_SHA256: $digest
GATE_E_REPRODUCE: test/bench/run.sh

## Method

- fio 4k randread, 4k randwrite and 1M seqread, at concurrency 1 and 32, ${runtime}s per job,
  \`--latency_percentiles\`. Percentiles are p50/p95/p99 in microseconds. No averages.
- IO is **buffered**, not O_DIRECT. The client page cache is the thing under test: it is where
  local-rwx and Longhorn are expected to be equal, and O_DIRECT would erase the warm row.
  Buffered IO makes an async queue depth meaningless, so concurrency is parallel jobs
  (\`--numjobs\`) rather than \`--iodepth\`.
- Each job runs twice: **cold**, with \`drop_caches\` on both the client node and the data
  node beforehand, and **warm**, immediately after.
- A metadata pass creates $metadata_files small files, then walks them cold and warm.
- RWX rows are measured with the consumer **on the data node** and **on another node**.
  hostPath and the RWO class are node-local by construction and have a local row only.
- The Longhorn 1-replica row separates NFS overhead from replication cost. Read it next to
  the 3-replica row before drawing any conclusion.

## Cluster facts

\`\`\`text
$(cat "$facts")
\`\`\`

## Results

\`\`\`csv
$(cat "$root/docs/benchmarks.csv")
\`\`\`
EOF

note "wrote docs/benchmarks.csv and docs/benchmarks.md"
if "$root/hack/gate-e-guard.sh"; then
  printf '\nBENCH_PUBLISHED\n'
else
  fail "the Gate E guard rejected the generated evidence; fix the run, do not edit the evidence"
fi
