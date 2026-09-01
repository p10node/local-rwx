#!/usr/bin/env bash
set -euo pipefail

scenario=${1:-}
case "$scenario" in manifest|helm|kustomize|upgrade) ;; *) echo "usage: $0 {manifest|helm|kustomize|upgrade}" >&2; exit 64;; esac
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cluster="local-rwx-${scenario}"
context="kind-${cluster}"
controller_image=ghcr.io/p10node/local-rwx-controller:v0.1.0
server_image=ghcr.io/p10node/local-rwx-server:v0.1.0
tools_image=local-rwx-tools:packaging

cleanup() {
  set +e
  kubectl --context "$context" -n local-rwx-acceptance delete pod consumer --force --grace-period=0 --wait=false --ignore-not-found >/dev/null 2>&1
  kind delete cluster --name "$cluster"
}
trap cleanup EXIT
cleanup

echo "== build local release images =="
docker build -t "$controller_image" -f "$root/build/controller/Dockerfile" "$root"
docker build -t "$server_image" "$root/build/server"
docker build -t "$tools_image" -f "$root/hack/spike/tools.Dockerfile" "$root"

echo "== create fresh kind cluster: $scenario =="
kind create cluster --name "$cluster" --config "$root/test/packaging/kind.yaml" --wait 120s
kind load docker-image --name "$cluster" "$controller_image" "$server_image" "$tools_image"
for node in "$cluster-worker" "$cluster-worker2"; do
  if ! docker exec "$node" test -x /usr/sbin/mount.nfs; then
    docker exec "$node" sh -c 'apt-get -o Acquire::Retries=3 update >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 install -y --no-install-recommends nfs-common >/dev/null'
  fi
done

case "$scenario" in
  manifest)
    kubectl --context "$context" apply -f "$root/deploy/manifest/local-rwx.yaml"
    ;;
  helm|upgrade)
    helm install local-rwx "$root/charts/local-rwx" --kube-context "$context" -n local-rwx --create-namespace
    ;;
  kustomize)
    kustomize build "$root/deploy/kustomize" | kubectl --context "$context" apply -f -
    ;;
esac
kubectl --context "$context" -n local-rwx-system rollout status deployment/local-rwx-controller --timeout=180s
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
  fsid_before=$(docker exec "$server_node" cat /var/lib/local-rwx/.local-rwx/shared-export-fsid)
  docker tag "$server_image" ghcr.io/p10node/local-rwx-server:upgrade
  kind load docker-image --name "$cluster" ghcr.io/p10node/local-rwx-server:upgrade
  echo "== helm upgrade server image =="
  helm upgrade local-rwx "$root/charts/local-rwx" --kube-context "$context" -n local-rwx --set-string server.image.tag=upgrade --wait --timeout 3m
  kubectl --context "$context" -n local-rwx-system rollout status deployment/local-rwx-controller --timeout=180s
  deadline=$((SECONDS + 120))
  until [ "$(kubectl --context "$context" -n local-rwx-server get deployment "$server_name" -o jsonpath='{.spec.template.spec.containers[0].image}')" = "ghcr.io/p10node/local-rwx-server:upgrade" ]; do
    if (( SECONDS >= deadline )); then
      echo "server Deployment did not adopt the Helm-upgraded server image" >&2
      exit 1
    fi
    sleep 2
  done
  kubectl --context "$context" -n local-rwx-server rollout status deployment/"$server_name" --timeout=180s
  test "$(docker exec "$server_node" cat /var/lib/local-rwx/.local-rwx/shared-export-fsid)" = "$fsid_before"
  test "$(kubectl --context "$context" -n local-rwx-acceptance get pod consumer -o jsonpath='{.metadata.uid}')" = "$consumer_uid"
  test "$(kubectl --context "$context" -n local-rwx-acceptance get pod consumer -o jsonpath='{.status.containerStatuses[0].restartCount}')" = "$consumer_restarts"
  test "$(kubectl --context "$context" -n local-rwx-acceptance exec consumer -- cat /data/acceptance.txt)" = "$value"
  kubectl --context "$context" -n local-rwx-acceptance exec consumer -- sh -c 'echo post-upgrade >> /data/acceptance.txt'
  ! kubectl --context "$context" -n local-rwx-acceptance logs consumer 2>&1 | grep -Eiq 'ESTALE|stale file handle'
  echo "UPGRADE_PASS fsid=$fsid_before consumer_uid=$consumer_uid restarts=$consumer_restarts"
fi

echo "ACCEPTANCE_PASS scenario=$scenario"
