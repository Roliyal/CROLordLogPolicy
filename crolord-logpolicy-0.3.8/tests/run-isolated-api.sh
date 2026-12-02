#!/usr/bin/env bash
set -euo pipefail
if [[ $# != 1 ]]; then
  printf 'Usage: BUILT_CONTROLLER=... bash tests/run-isolated-api.sh /path/to/kube-apiserver-etcd-kubectl
' >&2
  exit 2
fi
: "${BUILT_CONTROLLER:?Set BUILT_CONTROLLER to the local controller binary}"
if [[ ${CROLORD_TEST_AUTO_ONLY:-0} == 1 ]]; then
  : "${CROLORD_HELM_PATH:?Set CROLORD_HELM_PATH for the auto-attestation integration test}"
fi
assets=$1
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d /tmp/crolord-logpolicy-kube.XXXXXX)
etcd_pid=
api_pid=
cleanup() {
  [[ -z "$api_pid" ]] || { kill "$api_pid" 2>/dev/null || true; wait "$api_pid" 2>/dev/null || true; }
  [[ -z "$etcd_pid" ]] || { kill "$etcd_pid" 2>/dev/null || true; wait "$etcd_pid" 2>/dev/null || true; }
  rm -rf "$fixture"
}
trap cleanup EXIT
read -r etcd_port peer_port api_port < <(python3 - <<'PY'
import socket
sockets = [socket.socket() for _ in range(3)]
for sock in sockets:
    sock.bind(("127.0.0.1", 0))
print(*(sock.getsockname()[1] for sock in sockets))
PY
)
openssl genrsa -out "$fixture/sa.key" 2048 >/dev/null 2>&1
openssl rsa -in "$fixture/sa.key" -pubout -out "$fixture/sa.pub" >/dev/null 2>&1
test_token=$(openssl rand -hex 32)
printf '%s,local-qa-admin,local-qa-uid,system:masters\n' "$test_token" >"$fixture/tokens.csv"
cat >"$fixture/kubeconfig" <<CONFIG
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://127.0.0.1:$api_port
    insecure-skip-tls-verify: true
  name: isolated-envtest
contexts:
- context:
    cluster: isolated-envtest
    user: local-qa-admin
  name: isolated-envtest
current-context: isolated-envtest
users:
- name: local-qa-admin
  user:
    token: $test_token
CONFIG
chmod 600 "$fixture/kubeconfig"
"$assets/etcd" --name=qa --data-dir="$fixture/data"   --listen-client-urls="http://127.0.0.1:$etcd_port" --advertise-client-urls="http://127.0.0.1:$etcd_port"   --listen-peer-urls="http://127.0.0.1:$peer_port" --initial-advertise-peer-urls="http://127.0.0.1:$peer_port"   --initial-cluster="qa=http://127.0.0.1:$peer_port" >"$fixture/etcd.log" 2>&1 &
etcd_pid=$!
"$assets/kube-apiserver" --etcd-servers="http://127.0.0.1:$etcd_port" --cert-dir="$fixture/certs"   --secure-port="$api_port" --bind-address=127.0.0.1 --advertise-address=127.0.0.1   --endpoint-reconciler-type=none --authorization-mode=RBAC --token-auth-file="$fixture/tokens.csv"   --anonymous-auth=false --service-cluster-ip-range=10.83.0.0/16 --disable-admission-plugins=ServiceAccount   --service-account-issuer="https://127.0.0.1:$api_port" --service-account-key-file="$fixture/sa.pub"   --service-account-signing-key-file="$fixture/sa.key" >"$fixture/api.log" 2>&1 &
api_pid=$!
for ((i=0;i<52;i++)); do
  if curl --noproxy '*' -H "Authorization: Bearer $test_token" --max-time 1 -fksS "https://127.0.0.1:$api_port/readyz" >"$fixture/ready.log" 2>&1; then break; fi
  if ! kill -0 "$api_pid" 2>/dev/null || (( i==51 )); then cat "$fixture/ready.log" "$fixture/etcd.log"; tail -25 "$fixture/api.log"; exit 1; fi
  sleep .25
done
export KUBECTL_PATH="$assets/kubectl" KUBECONFIG="$fixture/kubeconfig" KUBE_QA_TMP="$fixture"
if [[ ${CROLORD_TEST_AUTO_ONLY:-0} != 1 ]]; then
  bash "$root/tests/integration.sh"
fi
if [[ -n ${CROLORD_HELM_PATH:-} ]]; then
  bash "$root/tests/auto-attest-api.sh"
fi
