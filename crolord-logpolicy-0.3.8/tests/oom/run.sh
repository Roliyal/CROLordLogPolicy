#!/usr/bin/env bash
# This opt-in drill is never run by Helm.
set -euo pipefail

fail() { printf '%s\n' "$*" >&2; exit 1; }

if (( $# < 2 || $# > 3 )); then
  printf '用法：%s crolord-oom-测试名 ACR镜像@sha256:… [Sidecar|DaemonSet]\n' "$0" >&2
  exit 2
fi
ns=$1
image=$2
mode=${3:-Sidecar}
region=us-west-1
project=${CROLORD_OOM_PROJECT:-example-project}
logstore=${CROLORD_OOM_LOGSTORE:-example-logstore}
[[ $ns =~ ^crolord-oom(-[a-z0-9]([-a-z0-9]*[a-z0-9])?)?$ && ${#ns} -le 63 ]] ||
  fail '请显式指定一个以 crolord-oom 开头的专用测试命名空间。'
[[ $image =~ ^[a-z0-9][a-z0-9.:-]*(/[a-z0-9][a-z0-9._-]*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]*)?@sha256:[a-f0-9]{64}$ ]] ||
  fail '请使用已验证的测试镜像 digest。'
[[ $mode == Sidecar || $mode == DaemonSet ]] || fail '可选模式为 Sidecar 或 DaemonSet。'
[[ $project =~ ^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$ && $logstore =~ ^[a-z0-9][a-z0-9_-]{0,61}[a-z0-9]$ ]] ||
  fail '无效的 SLS Project 或 Logstore。'

context=${ACK_CONTEXT:-$(kubectl config current-context)}
[[ -n $context ]] || fail '请先设置 KUBECONFIG 或 ACK_CONTEXT。'
k() { kubectl --context "$context" "$@"; }
kn() { k -n "$ns" "$@"; }
k get namespace "$ns" >/dev/null ||
  fail '请先创建专用测试命名空间并配置 ACR 拉取权限。'

run_stamp="$(date -u +%Y%m%d%H%M%S)$RANDOM"
name="crolord-oom-$run_stamp"
marker="crolordoom$run_stamp"
baseline="${marker}p"
crash="${marker}c"
policy_type=logpolicies.logging.crolord.roliyal.com
pod=

on_exit() {
  local code=$?
  if (( code != 0 )); then
    kn describe "$policy_type/$name" >&2 || true
    kn get pods -l "app.kubernetes.io/instance=$name" -o wide >&2 || true
    if [[ -n $pod ]]; then
      kn get pod "$pod" -o jsonpath='{.status.containerStatuses}{"\n"}' >&2 || true
    fi
  fi
  printf '测试资源 %s/%s。查完 SLS 后按 tests/oom/README.md 清理。\n' "$ns" "$name" >&2
}
trap on_exit EXIT

printf 'ACK %s，测试 %s/%s，模式 %s，SLS %s/%s。\n' "$context" "$ns" "$name" "$mode" "$project" "$logstore"
kn create -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $name
  labels:
    app.kubernetes.io/part-of: crolord-oom-acceptance
spec:
  replicas: 1
  progressDeadlineSeconds: 240
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1
  selector:
    matchLabels:
      app.kubernetes.io/instance: $name
  template:
    metadata:
      labels:
        app.kubernetes.io/instance: $name
    spec:
      automountServiceAccountToken: false
      nodeSelector:
        kubernetes.io/os: linux
        topology.kubernetes.io/region: "$region"
        memorylogs.example.com/pool: dedicated
        sls-logs.node-restriction.kubernetes.io/verified: "true"
      tolerations:
        - key: memorylogs.example.com/ram-logs
          operator: Equal
          value: required
          effect: NoSchedule
      securityContext:
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: oom-probe
          image: "$image"
          imagePullPolicy: IfNotPresent
          readinessProbe:
            exec:
              command: ["/oom-probe", "ping"]
            timeoutSeconds: 3
            periodSeconds: 2
          resources:
            requests:
              cpu: 10m
              memory: 32Mi
            limits:
              cpu: 250m
              memory: 32Mi
          securityContext:
            runAsUser: 65532
            runAsNonRoot: true
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
YAML
kn rollout status "deployment/$name" --timeout=4m
if [[ -n ${CROLORD_OOM_ATTACH_CHART:-} ]]; then
  : "${KUBECONFIG:?使用本次部署的独立 kubeconfig}"
  : "${CROLORD_OOM_HELM_REGISTRY_CONFIG:?需要临时 Helm registry 配置}"
  [[ $CROLORD_OOM_ATTACH_CHART =~ ^oci://[a-z0-9.-]+/[a-z0-9_-]+/crolord-logpolicy-attach@sha256:[a-f0-9]{64}$ ]] ||
    fail '需要当前发布的 ACR Helm Chart digest。'
  helm upgrade --install "$name" "$CROLORD_OOM_ATTACH_CHART" \
    --registry-config "$CROLORD_OOM_HELM_REGISTRY_CONFIG" \
    --kubeconfig "$KUBECONFIG" --kube-context "$context" -n "$ns" -f - <<YAML
workload: $name
mode: $mode
sls:
  region: "$region"
  project: "$project"
  logstore: "$logstore"
files:
  - container: oom-probe
    directory: /probe-output
    pattern: probe.log
    sizeLimit: 8Mi
YAML
else
  kn create -f - <<YAML
apiVersion: logging.crolord.roliyal.com/v1alpha1
kind: LogPolicy
metadata:
  name: $name
spec:
  targetRef:
    kind: Deployment
    name: $name
  mode: $mode
  sls:
    region: "$region"
    project: "$project"
    logstore: "$logstore"
  files:
    - container: oom-probe
      directory: /probe-output
      pattern: probe.log
      sizeLimit: 8Mi
YAML
fi
kn wait --for=condition=Ready "$policy_type/$name" --timeout=8m
identity=$(kn get "deployment/$name" \
  -o 'jsonpath={.spec.template.metadata.labels.logging\.crolord\.roliyal\.com/policy}')
[[ $identity =~ ^crolord-lp-[a-f0-9]{20}$ ]] || fail '原测试 Deployment 没有预期的 LogPolicy 标记。'
pod=$(kn get pods -l "app.kubernetes.io/instance=$name,logging.crolord.roliyal.com/policy=$identity" \
  --field-selector status.phase=Running -o 'jsonpath={.items[*].metadata.name}')
[[ $pod =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || fail '期望找到一个正在运行的测试 Pod。'

pod_state() {
  kn get pod "$pod" -o 'jsonpath={.metadata.uid}{"|"}{.status.containerStatuses[?(@.name=="oom-probe")].restartCount}{"|"}{.status.containerStatuses[?(@.name=="oom-probe")].lastState.terminated.reason}{"|"}{.status.initContainerStatuses[?(@.name=="crolord-loongcollector")].restartCount}'
}
state=$(pod_state)
IFS='|' read -r initial_uid initial_restarts _ initial_sidecar_restarts <<< "$state"
[[ -n $initial_uid && $initial_restarts =~ ^[0-9]+$ ]] || fail '测试 Pod 未报告容器状态。'
if [[ $mode == Sidecar ]]; then
  [[ $initial_sidecar_restarts =~ ^[0-9]+$ ]] || fail '缺少采集 Sidecar 的容器状态。'
fi

probe() { kn exec "$pod" -c oom-probe -- /oom-probe "$@"; }
probe write "$baseline"
probe verify "$baseline"
printf '正常基线 %sstdout %sstderr %sfile\n' "$baseline" "$baseline" "$baseline"
if [[ ${CROLORD_OOM_CONFIRM_BASELINE:-0} == 1 ]]; then
  printf '请在 SLS 查到三条基线后输入 yes 继续：' >&2
  read -r answer
  [[ $answer == yes ]] || fail '已停止，未触发 OOM。'
fi

printf '故障标记 %sstdout %sstderr %sfile\n' "$crash" "$crash" "$crash"
probe crash "$crash"
deadline=$((SECONDS + 120))
while true; do
  state=$(pod_state)
  IFS='|' read -r uid restart_count reason _ <<< "$state"
  [[ $uid == "$initial_uid" ]] || fail '测试 Pod UID 已变化，不能作为单容器 OOM 的证据。'
  if [[ $reason == OOMKilled && $restart_count =~ ^[0-9]+$ ]] &&
      (( restart_count == initial_restarts + 1 )); then
    break
  fi
  (( SECONDS < deadline )) || fail '未观测到同一 Pod 内一次 OOMKilled 容器重启。'
  sleep 2
done

kn wait --for=condition=Ready "pod/$pod" --timeout=3m
state=$(pod_state)
IFS='|' read -r uid restart_count reason sidecar_restarts <<< "$state"
[[ $uid == "$initial_uid" && $reason == OOMKilled ]] &&
  (( restart_count == initial_restarts + 1 )) ||
  fail '测试 Pod 或应用容器在验证期间再次重启。'
if [[ $mode == Sidecar ]]; then
  [[ $sidecar_restarts == "$initial_sidecar_restarts" ]] ||
    fail '采集 Sidecar 同时重启，不能作为采集器存活的证据。'
fi

previous=$(kn logs "$pod" -c oom-probe --previous)
grep -Fx -- "${crash}stdout" <<< "$previous"
grep -Fx -- "${crash}stderr" <<< "$previous"
probe verify "$crash"
printf '\nKubernetes 验证通过。Pod UID %s，应用重启 %s → %s，原因 %s。\n' \
  "$uid" "$initial_restarts" "$restart_count" "$reason"
printf '最后在 SLS %s/%s 查询下列三个故障标记，全部收到才通过端到端 OOM 验收。\n' "$project" "$logstore"
printf '"%sstdout" OR "%sstderr" OR "%sfile"\n' "$crash" "$crash" "$crash"
