#!/usr/bin/env bash
# Runs against the API created by run-isolated-api.sh.
set -euo pipefail
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
: "${CROLORD_HELM_PATH:?Set the Helm binary}"
: "${BUILT_CONTROLLER:?Set the controller binary}"
: "${KUBE_QA_TMP:?Set the fixture directory}"
[[ $KUBECONFIG == "$KUBE_QA_TMP/kubeconfig" ]]
k() { "$KUBECTL_PATH" --context isolated-envtest --request-timeout=5s "$@"; }
[[ $(k config view --minify -o jsonpath='{.clusters[0].cluster.server}') =~ ^https://127\.0\.0\.1:[0-9]+$ ]]

ns=auto-attestation
collector=fixture-loongcollector
collector_pod=ready-collector-fixture
node=auto-dedicated-fixture
pod=auto-probe-fixture
image=registry.example.test/fixture/controller@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
cache=/var/lib/kube-system-logtail-ds/checkpoint
first_boot=11111111-1111-4111-8111-111111111111
next_boot=22222222-2222-4222-8222-222222222222
proof_boot="$KUBE_QA_TMP/proof-boot"
proof_status="$KUBE_QA_TMP/proof-status"
probe_pid=
attestor_pid=
cleanup() {
  local status=$?
  for pid in "$attestor_pid" "$probe_pid"; do
    [[ -z $pid ]] || { kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; }
  done
  if ((status)); then
    cat "$KUBE_QA_TMP/auto-attestor.log" "$KUBE_QA_TMP/kubelet.log" >&2 || true
  fi
}
trap cleanup EXIT

k create namespace "$ns"
chart_args=(--namespace "$ns" --set nodeAutoAttestation.enabled=true
  --set-string controllerImage="$image" --set-string defaults.project=silicon-fixture
  --set-string defaults.logstore=native-logs --set-string collector.namespace="$ns"
  --set-string collector.name="$collector")
"$CROLORD_HELM_PATH" template test "$root/charts/crolord-logpolicy" "${chart_args[@]}" \
  --show-only templates/node-probe.yaml --show-only templates/node-attestor-rbac.yaml \
  --show-only templates/node-attestor-policy.yaml | k apply -f -
printf '%s\n' "$first_boot" >"$proof_boot"
printf 'ready\n' >"$proof_status"
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$KUBE_QA_TMP/kubelet.key" \
  -out "$KUBE_QA_TMP/kubelet.crt" -subj /CN=127.0.0.1 -days 1 >/dev/null 2>&1

python3 - "$KUBE_QA_TMP" "$ns" "$pod" "$node" "$cache" >"$KUBE_QA_TMP/kubelet.log" 2>&1 <<'PY' &
import datetime, http.server, json, pathlib, ssl, sys

root = pathlib.Path(sys.argv[1])
namespace, pod, node, cache = sys.argv[2:]

class Kubelet(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path.split("?")[0] != f"/containerLogs/{namespace}/{pod}/node-probe":
            self.send_error(404)
            return
        proof_boot = (root / "proof-boot").read_text().strip()
        data = (json.dumps({
            "version": 1, "nodeName": node, "podUID": (root / "probe-uid").read_text().strip(),
            "bootID": proof_boot, "cachePath": cache,
            "checkedAt": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "ready": (root / "proof-status").read_text().strip() == "ready",
        }) + "\n").encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

server = http.server.HTTPServer(("127.0.0.1", 0), Kubelet)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(root / "kubelet.crt", root / "kubelet.key")
server.socket = tls.wrap_socket(server.socket, server_side=True)
(root / "kubelet-port").write_text(str(server.server_port))
server.serve_forever()
PY
probe_pid=$!

await() {
  local limit=$((SECONDS + 40))
  until "$@"; do
    if ((SECONDS >= limit)); then
      printf 'Timed out: %s\n' "$*" >&2
      return 1
    fi
    sleep .25
  done
}
await test -s "$KUBE_QA_TMP/kubelet-port"
port=$(< "$KUBE_QA_TMP/kubelet-port")

k create -f - <<YAML
apiVersion: v1
kind: Node
metadata:
  name: $node
  labels:
    kubernetes.io/os: linux
    topology.kubernetes.io/region: us-west-1
    memorylogs.example.com/pool: dedicated
spec:
  taints:
    - key: memorylogs.example.com/ram-logs
      value: required
      effect: NoSchedule
YAML
node_boot() {
  k patch node "$node" --subresource=status --type=merge -p \
    "{\"status\":{\"nodeInfo\":{\"bootID\":\"$1\",\"operatingSystem\":\"linux\"},\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}],\"addresses\":[{\"type\":\"InternalIP\",\"address\":\"127.0.0.1\"}],\"daemonEndpoints\":{\"kubeletEndpoint\":{\"Port\":$port}}}}"
}
node_boot "$first_boot"
ds=crolord-logpolicy-node-probe
k -n "$ns" create -f - <<YAML
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: $collector
spec:
  selector:
    matchLabels:
      fixture: loongcollector
  template:
    metadata:
      labels:
        fixture: loongcollector
    spec:
      containers:
        - name: loongcollector
          image: registry.example.test/fixture/collector:v1
          env:
            - name: LOONG_BUFFER_FILE_PATH
              value: /cache
          volumeMounts:
            - name: root
              mountPath: /logtail_host
              readOnly: true
              mountPropagation: HostToContainer
            - name: cache
              mountPath: /cache
      volumes:
        - name: root
          hostPath:
            path: /
        - name: cache
          hostPath:
            path: $cache
YAML
make_pod() {
  local daemonset=$1 name=$2
  k -n "$ns" patch "daemonset/$daemonset" --subresource=status --type=merge \
    -p '{"status":{"observedGeneration":1,"currentNumberScheduled":1,"numberMisscheduled":0,"desiredNumberScheduled":1,"numberReady":1,"numberAvailable":1,"updatedNumberScheduled":1}}'
  k -n "$ns" get daemonset "$daemonset" -o json | python3 -c '
import json, sys
ds = json.load(sys.stdin)
name, node = sys.argv[1:]
template = ds["spec"]["template"]
print(json.dumps({"apiVersion":"v1","kind":"Pod",
    "metadata":{"name":name, "labels":template["metadata"]["labels"],
    "ownerReferences":[{"apiVersion":"apps/v1","kind":"DaemonSet","name":ds["metadata"]["name"],
        "uid":ds["metadata"]["uid"], "controller":True}]},
    "spec":dict(template["spec"], nodeName=node)}))
' "$name" "$node" | k -n "$ns" create -f -
}
make_pod "$ds" "$pod"
make_pod "$collector" "$collector_pod"
k -n "$ns" get pod "$pod" -o jsonpath='{.metadata.uid}' >"$KUBE_QA_TMP/probe-uid"
k -n "$ns" patch "pod/$pod" --subresource=status --type=merge -p \
  "{\"status\":{\"phase\":\"Running\",\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}],\"containerStatuses\":[{\"name\":\"node-probe\",\"image\":\"$image\",\"imageID\":\"$image\",\"ready\":true,\"restartCount\":0,\"state\":{\"running\":{}}}]}}"

sa=crolord-logpolicy-node-attestor
token_file="$KUBE_QA_TMP/auto-attestor-token"
k -n "$ns" create token "$sa" --duration=10m >"$token_file"
attestor_config="$KUBE_QA_TMP/auto-attestor-kubeconfig.json"
umask 077
k config view --raw --minify -o json | python3 -c '
import json, sys
cfg = json.load(sys.stdin)
cfg["users"][0]["user"] = {"token":open(sys.argv[1], encoding="utf-8").read().strip()}
json.dump(cfg, sys.stdout)
' "$token_file" >"$attestor_config"
rm -- "$token_file"
POD_NAMESPACE="$ns" PROBE_IMAGE="$image" CACHE_HOST_PATH="$cache" \
  LOGPOLICY_DAEMONSET_NAMESPACE="$ns" LOGPOLICY_DAEMONSET_NAME="$collector" LOGPOLICY_DAEMONSET_CONTAINER=loongcollector \
  "$BUILT_CONTROLLER" --node-attestor --kubeconfig "$attestor_config" \
  >"$KUBE_QA_TMP/auto-attestor.log" 2>&1 &
attestor_pid=$!

proof_is() {
  local observed
  observed=$(k get node "$node" -o 'jsonpath={.metadata.labels.sls-logs\.node-restriction\.kubernetes\.io/verified}{"|"}{.metadata.annotations.memorylogs\.example\.com/boot-id}')
  [[ $observed == "true|$1" ]]
}
proof_withdrawn() {
  local observed
  observed=$(k get node "$node" -o 'jsonpath={.metadata.labels.sls-logs\.node-restriction\.kubernetes\.io/verified}{"|"}{.metadata.annotations.memorylogs\.example\.com/boot-id}')
  [[ $observed == '|' ]]
}
# The probe is valid, but the node must wait for its collector. Use the
# kubelet request log to ensure the attestor has attempted reconciliation.
await test -s "$KUBE_QA_TMP/kubelet.log"
proof_withdrawn
k -n "$ns" patch "pod/$collector_pod" --subresource=status --type=merge -p \
  '{"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"loongcollector","image":"registry.example.test/fixture/collector:v1","imageID":"fixture","ready":true,"restartCount":0,"state":{"running":{}}}]}}'
await proof_is "$first_boot"
node_boot "$next_boot"
await proof_withdrawn
printf '%s\n' "$next_boot" >"$proof_boot"
await proof_is "$next_boot"
printf 'invalid\n' >"$proof_status"
await proof_withdrawn
printf '%s\n' 'PASS: real Kubernetes API registers, withdraws, refreshes and withdraws invalid automated Node proofs.'
