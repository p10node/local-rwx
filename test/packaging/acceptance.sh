#!/usr/bin/env bash
set -euo pipefail

scenario=${1:-}
case "$scenario" in manifest|helm|kustomize|upgrade) ;; *) echo "usage: $0 {manifest|helm|kustomize|upgrade}" >&2; exit 64;; esac
expected_backing_path=/var/lib/local-rwx
if [ "$scenario" = upgrade ]; then
  expected_backing_path=/var/lib/local-rwx-upgrade-custom
fi
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cluster=${LOCAL_RWX_ACCEPTANCE_CLUSTER:-local-rwx-${scenario}}
context="kind-${cluster}"
node_image=${LOCAL_RWX_ACCEPTANCE_NODE_IMAGE:-kindest/node:v1.35.0}
controller_image=ghcr.io/p10node/local-rwx-controller:v0.3.0
server_image=ghcr.io/p10node/local-rwx-server:v0.3.0
previous_controller_image=ghcr.io/p10node/local-rwx-controller:v0.1.0
previous_server_image=ghcr.io/p10node/local-rwx-server:v0.1.0
previous_commit=2a65cb42ece588705390949214af0385d6fdc128
tools_image=local-rwx-tools:packaging
n1_source=

cleanup() (
  set +e
  if kubectl --context "$context" get namespace local-rwx-acceptance >/dev/null 2>&1; then
    kubectl --context "$context" delete namespace local-rwx-acceptance --wait=true --timeout=180s >/dev/null 2>&1
  fi
  kind delete cluster --name "$cluster"
  if [ -n "$n1_source" ]; then rm -rf "$n1_source"; fi
  true
)
on_exit() {
  status=$?
  trap - EXIT
  if [ "$status" -ne 0 ]; then
    kubectl --context "$context" get nodes -o yaml >&2 || true
    kubectl --context "$context" -n local-rwx-server logs daemonset/local-rwx-agent --all-containers --prefix >&2 || true
    kubectl --context "$context" -n local-rwx-system logs deployment/local-rwx-controller --all-containers --prefix >&2 || true
  fi
  cleanup
  exit "$status"
}
trap on_exit EXIT
# Regression probe: cleanup must not leak `set +e` into its caller.
cleanup
case $- in
  *e*) echo "HARNESS_FAIL_CLOSED_PASS" ;;
  *) echo "cleanup disabled errexit in the acceptance shell" >&2; exit 1 ;;
esac

echo "== build local release images =="
docker build -t "$controller_image" -f "$root/build/controller/Dockerfile" "$root"
docker build -t "$server_image" "$root/build/server"
docker build -t "$tools_image" -f "$root/hack/spike/tools.Dockerfile" "$root"
if [ "$scenario" = upgrade ]; then
  git -C "$root" cat-file -e "${previous_commit}^{commit}"
  test "$(git -C "$root" show "$previous_commit:charts/local-rwx/Chart.yaml" | awk '$1 == "version:" {print $2}')" = "0.1.0"
  n1_source=$(mktemp -d "${TMPDIR:-/tmp}/local-rwx-v0.1.0.XXXXXX")
  git -C "$root" archive "$previous_commit" | tar -x -C "$n1_source"
  docker build -t "$previous_controller_image" -f "$n1_source/build/controller/Dockerfile" "$n1_source"
  docker build -t "$previous_server_image" "$n1_source/build/server"
fi

echo "== create fresh kind cluster: $scenario =="
kind create cluster --name "$cluster" --image "$node_image" --config "$root/test/packaging/kind.yaml" --wait 120s
kind load docker-image --name "$cluster" "$controller_image" "$server_image" "$tools_image"
if [ "$scenario" = upgrade ]; then
  kind load docker-image --name "$cluster" "$previous_controller_image" "$previous_server_image"
fi
for node in "$cluster-control-plane" "$cluster-worker" "$cluster-worker2"; do
  if ! docker exec "$node" test -x /usr/sbin/mount.nfs; then
    docker exec "$node" sh -c 'apt-get -o Acquire::Retries=3 update >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 install -y --no-install-recommends nfs-common >/dev/null'
  fi
done

assert_current_install() {
  kubectl --context "$context" -n local-rwx-system rollout status deployment/local-rwx-controller --timeout=180s
  kubectl --context "$context" -n local-rwx-server rollout status daemonset/local-rwx-agent --timeout=180s
  test "$(kubectl --context "$context" get storageclass local-rwx-hostpath -o jsonpath='{.volumeBindingMode}')" = "WaitForFirstConsumer"
  # Assert by volume name, not position: the agent's mount set changes as its
  # host access is narrowed, and a positional check silently asserts the wrong
  # volume when it does.
  agent_volumes=$(kubectl --context "$context" -n local-rwx-server get daemonset local-rwx-agent -o jsonpath='{range .spec.template.spec.volumes[*]}{.name}={.hostPath.path}:{.hostPath.type}{"\n"}{end}')
  printf '%s\n' "$agent_volumes" | grep -Fxq "host-proc=/proc:Directory"
  printf '%s\n' "$agent_volumes" | grep -Fxq "storage-root=$expected_backing_path:DirectoryOrCreate"
  # The agent must not mount host /: that exposes /var/lib/kubelet, which holds
  # every Secret mounted on the node.
  ! printf '%s\n' "$agent_volumes" | grep -Eq '=/:'
  test "$(kubectl --context "$context" auth can-i patch nodes --as=system:serviceaccount:local-rwx-server:local-rwx-agent 2>/dev/null || true)" = "no"
  kubectl --context "$context" auth can-i create networkpolicies.networking.k8s.io --as=system:serviceaccount:local-rwx-system:local-rwx-controller -n local-rwx-server | grep -Fx yes
  test "$(kubectl --context "$context" auth can-i delete nodes --as=system:serviceaccount:local-rwx-system:local-rwx-controller 2>/dev/null || true)" = "no"
  for node in "$cluster-control-plane" "$cluster-worker" "$cluster-worker2"; do
    deadline=$((SECONDS + 60))
    until [ -n "$(kubectl --context "$context" -n local-rwx-server get lease "$node" -o go-template='{{ index .metadata.annotations "local-rwx.p10node.io/free-bytes" }}' 2>/dev/null)" ] &&
      [ "$(kubectl --context "$context" -n local-rwx-server get lease "$node" -o go-template='{{ index .metadata.annotations "local-rwx.p10node.io/free-bytes-path" }}' 2>/dev/null)" = "$expected_backing_path" ] &&
      [ -n "$(kubectl --context "$context" -n local-rwx-server get lease "$node" -o go-template='{{ index .metadata.annotations "local-rwx.p10node.io/free-bytes-observed-at" }}' 2>/dev/null)" ]; do
      if (( SECONDS >= deadline )); then
        echo "agent did not publish complete free-space lease for $node" >&2
        exit 1
      fi
      sleep 1
    done
  done
  echo "INSTALL_OBJECTS_PASS hostpath=WaitForFirstConsumer agent=Ready proc=/proc telemetry=lease(bytes,path,time) agent_node_patch=no dedicated_rbac=create"
}

case "$scenario" in
  manifest)
    kubectl --context "$context" apply -f "$root/deploy/manifest/local-rwx.yaml"
    ;;
  helm)
    helm install local-rwx "$root/charts/local-rwx" --kube-context "$context" -n local-rwx --create-namespace
    ;;
  upgrade)
    helm install local-rwx "$root/test/packaging/fixtures/chart-v0.1.0" --kube-context "$context" -n local-rwx --create-namespace --set-string storageClass.path="$expected_backing_path"
    ;;
  kustomize)
    kustomize build "$root/deploy/kustomize" | kubectl --context "$context" apply -f -
    ;;
esac
if [ "$scenario" = upgrade ]; then
  kubectl --context "$context" -n local-rwx-system rollout status deployment/local-rwx-controller --timeout=180s
  test "$(helm list --kube-context "$context" -n local-rwx -o json | jq -r '.[0].chart')" = "local-rwx-0.1.0"
else
  assert_current_install
fi
kubectl --context "$context" create namespace local-rwx-acceptance
cat <<'YAML' | kubectl --context "$context" apply -f -
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared-data
  namespace: local-rwx-acceptance
spec:
  accessModes: [ReadWriteMany]
  storageClassName: local-rwx
  resources:
    requests:
      storage: 64Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: consumer
  namespace: local-rwx-acceptance
spec:
  restartPolicy: Never
  containers:
    - name: shell
      image: local-rwx-tools:packaging
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "sleep 3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: shared-data
YAML
kubectl --context "$context" -n local-rwx-acceptance wait pvc/shared-data --for=jsonpath='{.status.phase}'=Bound --timeout=180s
kubectl --context "$context" -n local-rwx-acceptance wait pod/consumer --for=condition=Ready --timeout=180s
pv=$(kubectl --context "$context" -n local-rwx-acceptance get pvc shared-data -o jsonpath='{.spec.volumeName}')
service_ip=$(kubectl --context "$context" get pv "$pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/service-cluster-ip}')
pv_server=$(kubectl --context "$context" get pv "$pv" -o jsonpath='{.spec.nfs.server}')
test "$service_ip" = "$pv_server"
value="${scenario}-$(date +%s)"
kubectl --context "$context" -n local-rwx-acceptance exec consumer -- sh -c "printf '%s\\n' '$value' > /data/acceptance.txt"
echo "PVC=$(kubectl --context "$context" -n local-rwx-acceptance get pvc shared-data -o jsonpath='{.status.phase}') PV=$pv NFS_SERVER=$pv_server IO=$(kubectl --context "$context" -n local-rwx-acceptance exec consumer -- cat /data/acceptance.txt)"

if [ "$scenario" = upgrade ]; then
  server_name=$(kubectl --context "$context" -n local-rwx-server get deployment -l app.kubernetes.io/name=local-rwx-server -o jsonpath='{.items[0].metadata.name}')
  consumer_uid=$(kubectl --context "$context" -n local-rwx-acceptance get pod consumer -o jsonpath='{.metadata.uid}')
  consumer_restarts=$(kubectl --context "$context" -n local-rwx-acceptance get pod consumer -o jsonpath='{.status.containerStatuses[0].restartCount}')
  server_node=$(kubectl --context "$context" get pv "$pv" -o jsonpath='{.metadata.annotations.local-rwx\.p10node\.io/node}')
  fsid_before=$(docker exec "$server_node" cat "$expected_backing_path/.local-rwx/shared-export-fsid")
  echo "== helm upgrade v0.1.0 fixture to current v0.3.0 chart =="
  helm upgrade local-rwx "$root/charts/local-rwx" --kube-context "$context" -n local-rwx --wait --timeout 3m
  assert_current_install
  test "$(helm list --kube-context "$context" -n local-rwx -o json | jq -r '.[0].chart')" = "local-rwx-0.3.0"
  test "$(helm list --kube-context "$context" -n local-rwx -o json | jq -r '.[0].app_version')" = "0.3.0"
  deadline=$((SECONDS + 120))
  until [ "$(kubectl --context "$context" -n local-rwx-server get deployment "$server_name" -o jsonpath='{.spec.template.spec.containers[0].image}')" = "$server_image" ]; do
    if (( SECONDS >= deadline )); then
      echo "server Deployment did not adopt v0.3.0 image after N-1 Helm upgrade" >&2
      exit 1
    fi
    sleep 2
  done
  kubectl --context "$context" -n local-rwx-server rollout status deployment/"$server_name" --timeout=180s
  test "$(docker exec "$server_node" cat "$expected_backing_path/.local-rwx/shared-export-fsid")" = "$fsid_before"
  test "$(kubectl --context "$context" -n local-rwx-acceptance get pod consumer -o jsonpath='{.metadata.uid}')" = "$consumer_uid"
  test "$(kubectl --context "$context" -n local-rwx-acceptance get pod consumer -o jsonpath='{.status.containerStatuses[0].restartCount}')" = "$consumer_restarts"
  test "$(kubectl --context "$context" -n local-rwx-acceptance exec consumer -- cat /data/acceptance.txt)" = "$value"
  kubectl --context "$context" -n local-rwx-acceptance exec consumer -- sh -c 'echo post-upgrade >> /data/acceptance.txt'
  ! kubectl --context "$context" -n local-rwx-acceptance logs consumer 2>&1 | grep -Eiq 'ESTALE|stale file handle'
  echo "UPGRADE_PASS from=0.1.0 to=0.3.0 fsid=$fsid_before consumer_uid=$consumer_uid restarts=$consumer_restarts"
fi

echo "ACCEPTANCE_PASS scenario=$scenario"
