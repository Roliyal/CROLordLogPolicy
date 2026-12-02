#!/usr/bin/env bash
# Use run-isolated-api.sh to create and destroy a loopback Kubernetes API.
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
: "${KUBECONFIG:?Use an isolated local Kubernetes fixture kubeconfig}"
: "${KUBECTL_PATH:?Set the isolated fixture kubectl path}"
: "${KUBE_QA_TMP:?Set the isolated fixture directory}"
: "${BUILT_CONTROLLER:?Set the built CROLord Controller path}"
[[ $KUBECONFIG == "$KUBE_QA_TMP/kubeconfig" && -d "$KUBE_QA_TMP" && -x "$BUILT_CONTROLLER" ]]
kc() { "$KUBECTL_PATH" --context isolated-envtest --request-timeout=7s "$@"; }
server=$(kc config view --minify -o 'jsonpath={.clusters[0].cluster.server}')
[[ $server =~ ^https://127\.0\.0\.1:[0-9]+$ ]] || exit 2

ns=lp-fixture
policy_type=logpolicies.logging.crolord.roliyal.com
pipeline_type=clusteraliyunpipelineconfigs.telemetry.alibabacloud.com
collector_ns=kube-system
collector_ds=loongcollector-ds
collector_container=loongcollector
node_name=logs-ram-fixture
shared_node=logs-shared-fixture
decoy_node=logs-shared-decoy
shared_digest=$(printf '%s' "$shared_node" | sha256sum | cut -c1-20)
shared_label=sls-logs.node-restriction.kubernetes.io/shared-node
shared_annotation=logging.crolord.roliyal.com/shared-node
cache_path=/var/lib/kube-system-logtail-ds/checkpoint
machine_group=k8s-group-test-cluster
legacy_group=original-daemonset-group
policy_label=logging.crolord.roliyal.com/policy
policy_uid_annotation=logging.crolord.roliyal.com/policy-uid
controller_ns=crolord-logpolicy-system
controller_sa=crolord-logpolicy
controller_pid=
standby_pid=
cleanup() {
  status=$?
  if [[ -n $standby_pid ]]; then
    kill "$standby_pid" 2>/dev/null || true
    wait "$standby_pid" 2>/dev/null || true
  fi
  if [[ -n $controller_pid ]]; then
    kill "$controller_pid" 2>/dev/null || true
    wait "$controller_pid" 2>/dev/null || true
  fi
  if (( status != 0 )); then
    cat "$KUBE_QA_TMP/controller.log" "$KUBE_QA_TMP/standby.log" 2>/dev/null || true
    kc -n "$ns" get "$policy_type" -o yaml >&2 || true
    kc -n "$ns" get deploy,rs,pod,svc -o wide >&2 || true
  fi
}
trap cleanup EXIT

await() {
  local description=$1
  shift
  local limit=$((SECONDS + 55))
  until "$@"; do
    if (( SECONDS >= limit )); then
      printf 'Timed out waiting for %s\n' "$description" >&2
      return 1
    fi
    if [[ -n $controller_pid ]] && ! kill -0 "$controller_pid" 2>/dev/null; then
      printf 'Controller exited while waiting for %s\n' "$description" >&2
      return 1
    fi
    sleep .3
  done
}

kn() { kc -n "$ns" "$@"; }
kc apply -f "$root/deploy/crd.yaml" -f "$root/deploy/rbac.yaml" -f "$root/tests/vendor-crd.yaml"
kc wait --for=condition=Established --timeout=25s "crd/$policy_type" "crd/$pipeline_type"
kc create namespace "$ns"
kc apply -f - <<YAML
apiVersion: v1
kind: Node
metadata:
  name: $node_name
  labels:
    kubernetes.io/os: linux
    topology.kubernetes.io/region: us-west-1
    topology.kubernetes.io/zone: us-west-1a
    memorylogs.example.com/pool: dedicated
spec:
  taints:
    - key: memorylogs.example.com/ram-logs
      value: required
      effect: NoSchedule
---
apiVersion: v1
kind: Node
metadata:
  name: $shared_node
  labels:
    kubernetes.io/os: linux
    topology.kubernetes.io/region: us-west-1
    topology.kubernetes.io/zone: us-west-1a
    memorylogs.example.com/pool: shared
---
apiVersion: v1
kind: Node
metadata:
  name: $decoy_node
  labels:
    kubernetes.io/os: linux
    topology.kubernetes.io/region: us-west-1
    topology.kubernetes.io/zone: us-west-1a
    memorylogs.example.com/pool: shared
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: $collector_ds
  namespace: $collector_ns
spec:
  selector:
    matchLabels:
      fixture: loongcollector
  template:
    metadata:
      labels:
        fixture: loongcollector
    spec:
      tolerations:
        - key: memorylogs.example.com/ram-logs
          operator: Equal
          value: required
          effect: NoSchedule
      containers:
        - name: $collector_container
          image: registry.example.test/fixture/collector:v1
          env:
            - name: LOONG_BUFFER_FILE_PATH
              value: /cache
            - name: ALICLOUD_LOG_DEFAULT_MACHINE_GROUP
              value: $machine_group
            - name: ALIYUN_LOGTAIL_USER_DEFINED_ID
              value: "\$(ALICLOUD_LOG_DEFAULT_MACHINE_GROUP),"
          volumeMounts:
            - name: run
              mountPath: /var/run/
            - name: root
              mountPath: /logtail_host
              readOnly: true
              mountPropagation: HostToContainer
            - name: cache
              mountPath: /cache
      volumes:
        - name: run
          hostPath:
            path: /var/run/
        - name: root
          hostPath:
            path: /
        - name: cache
          hostPath:
            path: $cache_path
YAML
# Generate the same four guarded resources a platform admin would install.
kc -n "$collector_ns" get daemonset "$collector_ds" -o json |
  python3 "$root/deploy/render-collector-storage-guard.py" --container "$collector_container" --host-cache-path "$cache_path" |
  kc apply -f -

reject_shadowing_mount() {
  local response
  if response=$(kc -n "$collector_ns" patch daemonset "$collector_ds" --dry-run=server --type=json \
    -p '[{"op":"add","path":"/spec/template/spec/containers/0/volumeMounts/-","value":{"name":"run","mountPath":"/logtail_host/var/log/pods/"}}]' 2>&1); then
    return 1
  fi
  [[ $response == *"LoongCollector storage must retain its approved cache hostPath and read-only host-root mounts"* ]]
}
await 'active collector admission guard rejecting a shadowed log mount' reject_shadowing_mount
run_mount=$(kc -n "$collector_ns" patch daemonset "$collector_ds" --dry-run=server --type=merge \
  -p '{"metadata":{"annotations":{"fixture.example/storage-guard":"checked"}}}' \
  -o 'jsonpath={.spec.template.spec.containers[0].volumeMounts[?(@.name=="run")].mountPath}')
[[ $run_mount == /var/run/ ]]
printf 'Collector admission accepts /var/run/ and rejects a mount shadowing the host logs.\n'

for fixture_node in "$node_name" "$shared_node" "$decoy_node"; do
  kc patch node "$fixture_node" --subresource=status --type=merge \
    -p "{\"status\":{\"nodeInfo\":{\"bootID\":\"test-boot-$fixture_node\",\"operatingSystem\":\"linux\"},\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\",\"reason\":\"Fixture\"}]}}"
done
attest_node() {
  local target=$1 approved_label=${2:-}
  kc patch node "$target" --type=merge -p "$(python3 - "$cache_path" "$target" "$shared_label" "$approved_label" <<'PY'
import json
import sys

cache, node, protected_label, approval = sys.argv[1:]
labels = {"sls-logs.node-restriction.kubernetes.io/verified": "true"}
if approval:
    labels[protected_label] = approval
boot_id = "test-boot-" + node
print(json.dumps({"metadata": {"labels": labels, "annotations": {
    "memorylogs.example.com/boot-id": boot_id,
    "memorylogs.example.com/cache-path": cache,
    "logging.crolord.roliyal.com/ds-files-boot-id": boot_id,
}}}))
PY
)"
}

bind_pod() {
  local target_ns=$1 pod=$2 target_node=$3
  printf '{"apiVersion":"v1","kind":"Binding","metadata":{"name":"%s","namespace":"%s"},"target":{"apiVersion":"v1","kind":"Node","name":"%s"}}\n' "$pod" "$target_ns" "$target_node" |
    kc create --raw "/api/v1/namespaces/$target_ns/pods/$pod/binding" -f -
}

mark_pod_ready() {
  local target_ns=$1 pod=$2 patch
  patch=$(kc -n "$target_ns" get pod "$pod" -o json | python3 -c '
import json, sys
spec = json.load(sys.stdin)["spec"]
def statuses(containers, init=False):
    result = []
    for c in containers:
        state = {"terminated":{"exitCode":0}} if init and c.get("restartPolicy") != "Always" else {"running":{}}
        result.append({"name":c["name"],"image":c["image"],"imageID":"fixture",
                       "restartCount":0,"ready":True,"state":state})
    return result
print(json.dumps({"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True","reason":"Fixture"}],
    "containerStatuses":statuses(spec["containers"]),"initContainerStatuses":statuses(spec.get("initContainers", []),True)}}))
')
  kc -n "$target_ns" patch pod "$pod" --subresource=status --type=merge -p "$patch"
}

create_collector_pod() {
  local pod=$1 target_node=$2
  kc -n "$collector_ns" get daemonset "$collector_ds" -o json | python3 -c '
import json, sys
ds = json.load(sys.stdin)
m = ds["metadata"]
template = ds["spec"]["template"]
print(json.dumps({"apiVersion":"v1","kind":"Pod","metadata":{
    "namespace":m["namespace"],"name":sys.argv[1],"labels":template["metadata"]["labels"],
    "ownerReferences":[{"apiVersion":"apps/v1","kind":"DaemonSet","name":m["name"],"uid":m["uid"],"controller":True}],
},"spec":template["spec"]}))
' "$pod" | kc create -f -
  bind_pod "$collector_ns" "$pod" "$target_node"
  mark_pod_ready "$collector_ns" "$pod"
}

create_collector_pod loongcollector-fixture "$node_name"
create_collector_pod loongcollector-shared-fixture "$shared_node"
create_collector_pod loongcollector-decoy-fixture "$decoy_node"
kc -n "$collector_ns" patch daemonset "$collector_ds" --subresource=status --type=merge \
  -p '{"status":{"observedGeneration":1,"currentNumberScheduled":3,"numberMisscheduled":0,"desiredNumberScheduled":3,"numberReady":3,"numberAvailable":3,"updatedNumberScheduled":3}}'

create_rollout_pod() {
  local name=$1 revision=$2 snapshot=$3 target_node=$4
  python3 - "$snapshot" "$revision" <<'PY' | kn create -f -
import json
import sys

deployment = json.load(open(sys.argv[1], encoding="utf-8"))
metadata, spec = deployment["metadata"], deployment["spec"]
name = metadata["name"]
revision = sys.argv[2]
template = spec["template"]
labels = dict(template["metadata"]["labels"], **{"pod-template-hash":"fake-"+revision})
template["metadata"]["labels"] = labels
print(json.dumps({"apiVersion":"apps/v1","kind":"ReplicaSet","metadata":{
    "namespace":metadata["namespace"],"name":name+"-"+revision,"labels":labels,
    "ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":name,"uid":metadata["uid"],"controller":True}],
},"spec":{"replicas":1,"selector":{"matchLabels":labels},"template":template}}))
PY
  kn get replicaset "$name-$revision" -o json | python3 -c '
import json,sys
rs = json.load(sys.stdin)
metadata, template = rs["metadata"], rs["spec"]["template"]
m = dict(template["metadata"])
m.update({"namespace":metadata["namespace"],"name":metadata["name"]+"-pod",
          "ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":metadata["name"],"uid":metadata["uid"],"controller":True}]})
print(json.dumps({"apiVersion":"v1","kind":"Pod","metadata":m,"spec":template["spec"]}))
' | kn create -f -
  bind_pod "$ns" "$name-$revision-pod" "$target_node"
  mark_pod_ready "$ns" "$name-$revision-pod"
}

declare -A workload_node=([daemon-web]=$node_name [sidecar-web]=$shared_node)
for name in daemon-web sidecar-web; do
  kn create -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $name
spec:
  replicas: 1
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1
  selector:
    matchLabels:
      app: $name
  template:
    metadata:
      labels:
        app: $name
    spec:
      containers:
        - name: nginx
          image: registry.example.test/fixture/nginx:stable
          command: ["/usr/sbin/nginx"]
          args: ["-g", "daemon off;"]
          ports:
            - name: http
              containerPort: 8080
          readinessProbe:
            tcpSocket:
              port: http
          securityContext:
            allowPrivilegeEscalation: false
          volumeMounts:
            - name: existing-logs
              mountPath: /var/log/app
      volumes:
        - name: existing-logs
          emptyDir:
            sizeLimit: 16Mi
---
apiVersion: v1
kind: Service
metadata:
  name: $name
spec:
  selector:
    app: $name
  ports:
    - name: http
      port: 8080
      targetPort: http
YAML
  kn patch deployment "$name" --subresource=status --type=merge \
    -p '{"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}'
  kn get deployment "$name" -o json >"$KUBE_QA_TMP/$name.before.json"
  kn get service "$name" -o json >"$KUBE_QA_TMP/$name.service.before.json"
  create_rollout_pod "$name" old "$KUBE_QA_TMP/$name.before.json" "${workload_node[$name]}"
  kn get pod "$name-old-pod" -o jsonpath='{.metadata.uid}|{.metadata.resourceVersion}' >"$KUBE_QA_TMP/$name.pod.before"
done

create_policy() {
  local target=$1 mode=$2
  {
    cat <<YAML
apiVersion: logging.crolord.roliyal.com/v1alpha1
kind: LogPolicy
metadata:
  name: $target-logs
YAML
    if [[ "$mode" == Sidecar ]]; then
      cat <<YAML
  annotations:
    $shared_annotation: $shared_node
YAML
    fi
    cat <<YAML
spec:
  targetRef:
    kind: Deployment
    name: $target
  files:
    - container: nginx
      directory: /var/log/app
      pattern: '*.log'
      sizeLimit: 32Mi
YAML
    if [[ "$mode" == Sidecar ]]; then
      cat <<YAML
  mode: Sidecar
  sls:
    region: us-west-1
    project: silicon-fixture
    logstore: native-logs
YAML
    fi
  } | kn create -f -
}
create_policy daemon-web DaemonSet

if kn patch "$policy_type" daemon-web-logs --type=merge -p '{"spec":{"mode":"Sidecar","sls":{"region":"us-west-1","project":"silicon-fixture","logstore":"mutated"}}}' \
  >"$KUBE_QA_TMP/immutable.log" 2>&1; then
  printf 'An immutable policy change was unexpectedly accepted\n' >&2
  exit 1
fi
grep -F 'spec is immutable' "$KUBE_QA_TMP/immutable.log"

principal="system:serviceaccount:$controller_ns:$controller_sa"
assert_denied() {
  local answer
  answer=$(kc auth can-i --as="$principal" "$@" 2>/dev/null) || true
  [[ $answer == no ]]
}
assert_denied create deployments.apps -n "$ns"
assert_denied patch services -n "$ns"
assert_denied patch daemonsets.apps -n "$collector_ns"
assert_denied get secrets -n "$ns"
assert_denied create leases.coordination.k8s.io -n "$ns"
assert_denied update leases.coordination.k8s.io/another-controller -n "$controller_ns"

controller_config="$KUBE_QA_TMP/controller-kubeconfig.json"
umask 077
kc -n "$controller_ns" create token "$controller_sa" --duration=10m >"$KUBE_QA_TMP/controller-token"
kc config view --raw --minify -o json | python3 -c '
import json, sys
kube = json.load(sys.stdin)
kube["users"][0]["user"] = {"token":open(sys.argv[1], encoding="utf-8").read().strip()}
json.dump(kube,sys.stdout)
' "$KUBE_QA_TMP/controller-token" >"$controller_config"
rm -- "$KUBE_QA_TMP/controller-token"

free_port() {
  python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
}
probe_port=$(free_port)
export LOGPOLICY_MACHINE_GROUP="$legacy_group" LOGPOLICY_DAEMONSET_NAMESPACE="$collector_ns"
export LOGPOLICY_DAEMONSET_NAME="$collector_ds" LOGPOLICY_DAEMONSET_CONTAINER="$collector_container"
export LOGPOLICY_ACCOUNT_ID=1234567890123456
export LOGPOLICY_SIDECAR_IMAGE=registry.example.test/fixture/collector@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
export LOGPOLICY_DEFAULT_SLS_PROJECT=silicon-fixture LOGPOLICY_DEFAULT_SLS_LOGSTORE=native-logs
start_controller() {
  HEALTH_BIND_ADDRESS="127.0.0.1:$probe_port" "$BUILT_CONTROLLER" --kubeconfig="$controller_config" \
    >>"$KUBE_QA_TMP/controller.log" 2>&1 &
  controller_pid=$!
}
start_controller
controller_ready() { curl --noproxy '*' -fsS --max-time 1 -o /dev/null "http://127.0.0.1:$probe_port/readyz"; }
await 'controller using its deployed ServiceAccount' controller_ready

observed_status() {
  [[ $(kn get "$policy_type" daemon-web-logs -o jsonpath='{.status.observedGeneration}') == 1 ]]
}
unmodified_templates() {
  for target in daemon-web sidecar-web; do
    [[ $(kn get deployment "$target" -o jsonpath='{.metadata.generation}') == 1 ]] || return 1
  done
}
await 'existing explicit-group policy evaluated before attestation' observed_status
unmodified_templates
[[ -z $(kc get "$pipeline_type" -o name) ]]
before_proof=$(kn get "$policy_type" daemon-web-logs \
  -o 'jsonpath={.status.conditions[?(@.type=="Ready")].message}')
[[ $before_proof == *'no currently ready, storage-attested nodes'* ]]
printf 'Policy reached node attestation. No pipeline or workload change before proof.\n'
attest_node "$node_name"

pipeline_count() { [[ $(kc get "$pipeline_type" -o name | wc -l) == "$1" ]]; }
await 'two existing explicit-group rules' pipeline_count 2
[[ $(kn get "$policy_type" daemon-web-logs -o jsonpath='{.spec.mode}|{.status.resolvedSLS.project}|{.status.resolvedSLS.logstore}') == 'DaemonSet|silicon-fixture|native-logs' ]]
unmodified_templates
kill "$controller_pid"
wait "$controller_pid"
export LOGPOLICY_DEFAULT_SLS_PROJECT=silicon-new LOGPOLICY_DEFAULT_SLS_LOGSTORE=new-logs
unset LOGPOLICY_MACHINE_GROUP
attest_node "$decoy_node" "shared-$shared_digest"
create_policy sidecar-web Sidecar
start_controller
await 'controller with no explicit group and changed platform defaults' controller_ready
shared_policy_blocked() {
  [[ $(kn get "$policy_type" sidecar-web-logs -o 'jsonpath={.status.conditions[?(@.type=="Ready")].reason}') == WaitingForVerifiedStorage ]]
}
await 'shared placement waits for attestation of the exact target node' shared_policy_blocked
unmodified_templates
[[ $(kc get "$pipeline_type" -o name | wc -l) == 2 ]]
attest_node "$shared_node" "shared-$shared_digest"
await 'four vendor pipelines for both modes' pipeline_count 4
kc get "$pipeline_type" -o json >"$KUBE_QA_TMP/pipelines.json"
python3 - "$KUBE_QA_TMP/pipelines.json" "$machine_group" "$legacy_group" "$ns" "$policy_label" <<'PY'
import json
import sys

items = json.load(open(sys.argv[1], encoding="utf-8"))["items"]
group, legacy, ns, label = sys.argv[2:]
native, daemon_files, sidecar_files = {}, [], []
for item in items:
    spec = item["spec"]
    assert spec["project"] == {"name":"silicon-fixture"}, spec
    assert len(spec["config"]["inputs"]) == len(spec["config"]["flushers"]) == 1
    rule, flusher = spec["config"]["inputs"][0], spec["config"]["flushers"][0]
    assert flusher["Endpoint"] == "us-west-1-intranet.log.aliyuncs.com"
    assert flusher["Logstore"] == "native-logs"
    machine_groups = spec["machineGroups"]
    identity = item["metadata"]["labels"][label]
    if rule["Type"] == "input_container_stdio":
        assert len(machine_groups) == 1
        assert rule["IgnoringStdout"] is False and rule["IgnoringStderr"] is False
        assert rule["AllowingIncludedByMultiConfigs"] is False
        assert rule["ContainerFilters"]["K8sNamespaceRegex"] == "^" + ns + "$"
        assert rule["ContainerFilters"]["IncludeK8sLabel"] == {label:identity}
        native[identity] = machine_groups[0]["name"]
    else:
        assert rule["Type"] == "input_file"
        if rule["EnableContainerDiscovery"]:
            assert machine_groups == [{"name":legacy}]
            assert rule["FilePaths"] == ["/var/log/app/*.log"]
            assert rule["EnableContainerDiscovery"] is True
            assert rule["ContainerFilters"]["IncludeK8sLabel"] == {label:identity}
            daemon_files.append(identity)
        else:
            assert machine_groups == [{"name":identity}]
            assert rule["FilePaths"] == ["/ack-memory-logs/input/nginx/files-0/*.log"]
            assert rule["EnableContainerDiscovery"] is False
            assert not rule.get("ContainerFilters")
            sidecar_files.append(identity)
assert len(daemon_files) == len(sidecar_files) == 1
assert sorted(native) == sorted(daemon_files + sidecar_files)
assert native[daemon_files[0]] == legacy
assert native[sidecar_files[0]] == group
print("Verified automatic DaemonSet group discovery, existing group preservation and exclusive file routes")
PY

while IFS=$'\t' read -r name patch; do
  kc patch "$pipeline_type" "$name" --subresource=status --type=merge -p "$patch"
done < <(python3 - "$KUBE_QA_TMP/pipelines.json" <<'PY'
import json
import sys

for item in json.load(open(sys.argv[1], encoding="utf-8"))["items"]:
    print(item["metadata"]["name"], json.dumps({"status":{"success":True,"lastAppliedConfig":item["spec"]}}), sep="\t")
PY
)

deployment_patched() {
  for target in daemon-web sidecar-web; do
    [[ $(kn get deployment "$target" -o jsonpath='{.metadata.generation}') == 2 ]] || return 1
  done
}
await 'in-place patch of each original Deployment after SLS ack' deployment_patched

for name in daemon-web sidecar-web; do
  kn get deployment "$name" -o json >"$KUBE_QA_TMP/$name.after.json"
  kn get service "$name" -o json >"$KUBE_QA_TMP/$name.service.after.json"
done
[[ $(kn get deployment -o name | wc -l) == 2 ]]
[[ $(kn get service -o name | wc -l) == 2 ]]

python3 - "$KUBE_QA_TMP" "$policy_label" "$policy_uid_annotation" "$shared_annotation" "$shared_node" "$shared_label" "shared-$shared_digest" <<'PY'
import json
from pathlib import Path
import sys

root = Path(sys.argv[1])
label, uid_annotation, shared_annotation, shared_node, shared_label, shared_approval = sys.argv[2:]
def load(name):
    return json.loads((root / name).read_text())
for name in ("daemon-web", "sidecar-web"):
    before = load(name + ".before.json")
    after = load(name + ".after.json")
    assert after["metadata"]["uid"] == before["metadata"]["uid"]
    old_spec = before["spec"]
    spec = after["spec"]
    assert {key:value for key,value in spec.items() if key != "template"} == {key:value for key,value in old_spec.items() if key != "template"}
    t = spec["template"]
    assert t["metadata"]["labels"]["app"] == name
    assert t["metadata"]["labels"][label].startswith("crolord-lp-")
    assert t["metadata"]["annotations"][uid_annotation]
    old_pod, new_pod = old_spec["template"]["spec"], t["spec"]
    assert new_pod["nodeSelector"]["sls-logs.node-restriction.kubernetes.io/verified"] == "true"
    if name == "daemon-web":
        assert new_pod["nodeSelector"]["memorylogs.example.com/pool"] == "dedicated"
        assert shared_label not in new_pod["nodeSelector"]
        assert shared_annotation not in t["metadata"]["annotations"]
        assert {"key":"memorylogs.example.com/ram-logs","operator":"Equal","value":"required","effect":"NoSchedule"} in new_pod["tolerations"]
    else:
        assert new_pod["nodeSelector"]["memorylogs.example.com/pool"] == "shared"
        assert new_pod["nodeSelector"][shared_label] == shared_approval
        assert t["metadata"]["annotations"][shared_annotation] == shared_node
        assert all(toleration["key"] != "memorylogs.example.com/ram-logs" for toleration in new_pod.get("tolerations", []))
        terms = new_pod["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
        assert len(terms) == 1
        assert terms[0]["matchFields"] == [{"key": "metadata.name", "operator": "In", "values": [shared_node]}]
    a, b = old_pod["containers"][0], new_pod["containers"][0]
    assert {k:v for k,v in a.items() if k != "volumeMounts"} == {k:v for k,v in b.items() if k != "volumeMounts"}
    volume = next(m["name"] for m in b["volumeMounts"] if m["mountPath"] == "/var/log/app")
    assert {"name":volume, "emptyDir":{"medium":"Memory","sizeLimit":"32Mi"}} in new_pod["volumes"]
    assert len(new_pod["containers"]) == 1
    if name == "daemon-web":
        assert not new_pod.get("initContainers")
    else:
        collectors = [c for c in new_pod.get("initContainers", []) if c["name"] == "crolord-loongcollector"]
        assert len(collectors) == 1 and collectors[0]["restartPolicy"] == "Always"
        assert any(m["name"] == volume and m.get("readOnly") is True and m["mountPath"] == "/ack-memory-logs/input/nginx/files-0" for m in collectors[0]["volumeMounts"])
        assert all("hostPath" not in v for v in new_pod["volumes"])
    old_svc, new_svc = load(name + ".service.before.json"), load(name + ".service.after.json")
    assert old_svc["metadata"]["resourceVersion"] == new_svc["metadata"]["resourceVersion"]
    assert old_svc["spec"] == new_svc["spec"]
print("Verified same Deployment UID, strategy, replicas, selector, original app command and Service")
PY

for name in daemon-web sidecar-web; do
  # Simulate the native Deployment reconciliation after checking that both
  # original Pods are still there and were not modified while applying policy.
  old_before=$(cat "$KUBE_QA_TMP/$name.pod.before")
  old_after=$(kn get pod "$name-old-pod" -o jsonpath='{.metadata.uid}|{.metadata.resourceVersion}')
  [[ $old_after == "$old_before" ]]
  create_rollout_pod "$name" new "$KUBE_QA_TMP/$name.after.json" "${workload_node[$name]}"
  kn delete pod "$name-old-pod" --grace-period=0 --force --wait=true
  kn patch deployment "$name" --subresource=status --type=merge \
    -p '{"status":{"observedGeneration":2,"replicas":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}'
done

policy_ready() {
  local target=$1
  [[ $(kn get "$policy_type" "$target-logs" -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}|{.status.conditions[?(@.type=="Ready")].reason}') == 'True|WorkloadReady' ]]
}
await 'DaemonSet LogPolicy Ready' policy_ready daemon-web
await 'hybrid Sidecar LogPolicy Ready on the exact shared node' policy_ready sidecar-web
deployment_patched
printf '%s\n' 'PASS: dedicated DaemonSet and exact shared-node Sidecar placements converge on their original Deployments.'

# Use the deployed ServiceAccount and a real Lease on the same test API.
kill "$controller_pid"
wait "$controller_pid"
controller_pid=
export LOGPOLICY_LEASE_NAMESPACE="$controller_ns"
LOGPOLICY_POD_NAME=controller-primary LOGPOLICY_POD_UID=primary-uid start_controller

lease_holder_is() {
  [[ $(kc -n "$controller_ns" get lease crolord-logpolicy --ignore-not-found \
    -o jsonpath='{.spec.holderIdentity}') == "$1" ]]
}
await 'primary to acquire the Lease' lease_holder_is controller-primary/primary-uid
await 'primary health endpoint' controller_ready

standby_port=$(free_port)
LOGPOLICY_POD_NAME=controller-standby LOGPOLICY_POD_UID=standby-uid \
  HEALTH_BIND_ADDRESS="127.0.0.1:$standby_port" "$BUILT_CONTROLLER" --kubeconfig="$controller_config" \
  >"$KUBE_QA_TMP/standby.log" 2>&1 &
standby_pid=$!
standby_ready() {
  kill -0 "$standby_pid" 2>/dev/null &&
    curl --noproxy '*' -fsS --max-time 1 -o /dev/null "http://127.0.0.1:$standby_port/readyz"
}
await 'standby readiness without leadership' standby_ready
lease_holder_is controller-primary/primary-uid

# An abrupt exit leaves the Lease in place. Only the standby can restore
# the deliberately cleared Ready condition after acquiring that Lease.
kill -KILL "$controller_pid"
wait "$controller_pid" 2>/dev/null || true
controller_pid=
kn patch "$policy_type" daemon-web-logs --subresource=status --type=merge -p '{"status":{"conditions":[]}}'
lease_holder_is controller-primary/primary-uid
await 'standby to acquire the expired Lease' lease_holder_is controller-standby/standby-uid
await 'new leader to reconcile a real policy' policy_ready daemon-web
printf '%s\n' 'PASS: standby is Ready, acquires the expired Lease, and resumes policy reconciliation.'
