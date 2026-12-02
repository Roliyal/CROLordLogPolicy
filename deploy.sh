#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
SOURCE="$ROOT/crolord-logpolicy-0.3.8"
SYSTEM=crolord-logpolicy-system
RELEASE=crolord-logpolicy
POLICY=logpolicies.logging.crolord.roliyal.com
PIPELINES=clusteraliyunpipelineconfigs.telemetry.alibabacloud.com
CACHE=/var/lib/kube-system-logtail-ds/checkpoint
REGION=us-west-1

fail() { printf '%s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null || fail "需要 $1"; }

usage() {
  cat <<'HELP'
用法
  bash deploy.sh build                                  构建 Controller 与两个 Chart
  bash deploy.sh push                                   推送 Controller 并输出 digest 镜像引用
  bash deploy.sh guard [--apply]                         输出采集器准入规则，或经服务端预演后安装
  bash deploy.sh check [--files] NODE_A NODE_B [NODE...]  只读检查共享节点、采集器和 SLS 接入点
  bash deploy.sh install                                部署 CRD 并安装或升级平台 Controller
  bash deploy.sh attach NAMESPACE RELEASE VALUES.yaml   用 App Chart 接入现有 Deployment
  bash deploy.sh verify NAMESPACE POLICY_NAME            检查策略、规则和应用滚动发布

ACK 命令需要 ACK_CONTEXT，可选 KUBECONFIG。push 需要 CONTROLLER_REPOSITORY，
可选 CHART_OCI_TARGET。install 需要 CONTROLLER_IMAGE、SLS_PROJECT、SLS_LOGSTORE，
可选 PLATFORM_VALUES 文件。实例和 CLI 凭证由操作者已有的工具提供。
HELP
}

connect() {
  need kubectl
  need jq
  : "${ACK_CONTEXT:?请设置 ACK_CONTEXT}"
  k=(kubectl --context "$ACK_CONTEXT")
  h=(helm --kube-context "$ACK_CONTEXT")
  if [[ -n ${KUBECONFIG:-} ]]; then
    [[ -f "$KUBECONFIG" ]] || fail 'KUBECONFIG 需指向一个可读的文件'
    k+=(--kubeconfig "$KUBECONFIG")
    h+=(--kubeconfig "$KUBECONFIG")
  fi
  printf 'ACK context %s\n' "$ACK_CONTEXT" >&2
}

collector_rules() {
  need python3
  "${k[@]}" -n kube-system get daemonset loongcollector-ds -o json |
    python3 "$SOURCE/deploy/render-collector-storage-guard.py" \
      --container loongcollector --host-cache-path "$CACHE"
}

check() {
  local files=false node info deploy uid cache collector endpoints host value
  if [[ ${1:-} == --files ]]; then
    files=true
    shift
  fi
  need sha256sum
  (( $# >= 2 && $# <= 16 )) || fail 'sharedNodes 需要 2 至 16 个节点名'
  local -A seen=()
  for node in "$@"; do
    [[ "$node" =~ ^[a-z0-9][-a-z0-9.]*$ && -z ${seen[$node]:-} ]] ||
      fail "无效或重复的节点名 $node"
    seen[$node]=1
  done
  "${k[@]}" get crd "$PIPELINES" >/dev/null
  collector_rules >/dev/null
  deploy=$("${k[@]}" -n kube-system get daemonset loongcollector-ds -o json)
  uid=$(jq -er '.metadata.uid' <<< "$deploy")
  cache=$(jq -er '.spec.template.spec.containers[] | select(.name=="loongcollector")
    | .env[] | select(.name=="LOONG_BUFFER_FILE_PATH") | .value' <<< "$deploy")
  endpoints=$("${k[@]}" -n kube-system get configmap alibaba-log-configuration \
    -o jsonpath='{.data.log-endpoint}')
  host=${endpoints#https://}
  host=${host#http://}
  [[ "$host" == "$REGION-intranet.log.aliyuncs.com" ]] ||
    fail '现有 LoongCollector 配置未指向硅谷标准内网接入点，请通过 ACK 组件配置确认'
  printf 'SLS 组件接入点 %s\n' "$host"

  for node in "$@"; do
    info=$("${k[@]}" get node "$node" -o json)
    value=$(printf '%s' "$node" | sha256sum)
    jq -e --arg region "$REGION" --arg cache "$CACHE" --arg shared "shared-${value:0:20}" \
      --argjson files "$files" '
      . as $n | $n.metadata.labels as $labels | $n.metadata.annotations as $a |
      $n.status.nodeInfo.bootID as $boot |
      $n.status.nodeInfo.operatingSystem == "linux" and ($n.spec.unschedulable != true) and
      ($n.metadata.deletionTimestamp == null) and any($n.status.conditions[]; .type == "Ready" and .status == "True") and
      $labels["topology.kubernetes.io/region"] == $region and $labels["memorylogs.example.com/pool"] == "shared" and
      $labels["sls-logs.node-restriction.kubernetes.io/verified"] == "true" and
      $labels["sls-logs.node-restriction.kubernetes.io/shared-node"] == $shared and
      ($boot | type == "string" and length > 0) and $a["memorylogs.example.com/boot-id"] == $boot and
      $a["memorylogs.example.com/cache-path"] == $cache and
      (if $files then $a["logging.crolord.roliyal.com/ds-files-boot-id"] == $boot else true end)
    ' <<< "$info" >/dev/null || fail "$node 当前启动的共享存储证明或就绪状态未通过"

    collector=$("${k[@]}" -n kube-system get pods --field-selector "spec.nodeName=$node" -o json |
      jq -er --arg uid "$uid" '
      [.items[] | select(.metadata.deletionTimestamp == null) |
        select(any(.metadata.ownerReferences[]?; .controller == true and .kind == "DaemonSet" and .uid == $uid)) |
        select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) |
        .metadata.name] | if length == 1 then .[0] else error("未找到唯一 Ready LoongCollector Pod") end')
    "${k[@]}" -n kube-system exec "$collector" -c loongcollector -- sh -ec '
      test "$(stat -f -c %T "$1")" = tmpfs
      test "$(stat -f -c %T "$2")" = tmpfs
      test "$(stat -f -c %T "$3")" = tmpfs
      test "$(stat -Lc %d:%i "$2")" = "$(stat -Lc %d:%i "$3")"
      test -w "$2"
    ' _ /logtail_host/var/log/pods "$cache" "/logtail_host$CACHE"
    printf '%s · %s · CRI 和发送缓存均为 tmpfs\n' "$node" "$collector"
  done
}

case "${1:-help}" in
  build)
    [[ $# == 1 ]] || fail 'build 不接受位置参数'
    exec bash "$SOURCE/deploy/build-release.sh"
    ;;
  push)
    [[ $# == 1 ]] || fail 'push 不接受位置参数'
    : "${CONTROLLER_REPOSITORY:?请设置 CONTROLLER_REPOSITORY}"
    need docker
    if [[ -n ${CHART_OCI_TARGET:-} ]]; then
      need helm
      [[ "$CHART_OCI_TARGET" == oci://* ]] || fail 'CHART_OCI_TARGET 必须以 oci:// 开头'
      for chart in crolord-logpolicy crolord-logpolicy-attach; do
        [[ -f "$SOURCE/helm/$chart-0.3.8.tgz" ]] || fail '请先运行 build'
      done
    fi
    image=$(bash "$SOURCE/deploy/push-image.sh" "$CONTROLLER_REPOSITORY")
    if [[ -n ${CHART_OCI_TARGET:-} ]]; then
      helm push "$SOURCE/helm/crolord-logpolicy-0.3.8.tgz" "$CHART_OCI_TARGET" >&2
      helm push "$SOURCE/helm/crolord-logpolicy-attach-0.3.8.tgz" "$CHART_OCI_TARGET" >&2
    fi
    printf '%s\n' "$image"
    ;;
  guard)
    connect
    if [[ $# == 1 ]]; then
      collector_rules
    elif [[ $# == 2 && $2 == --apply ]]; then
      rules=$(collector_rules)
      printf '%s\n' "$rules" | "${k[@]}" apply --server-side --dry-run=server -f -
      printf '%s\n' "$rules" | "${k[@]}" apply --server-side -f -
    else
      fail '用法 deploy.sh guard [--apply]'
    fi
    ;;
  install)
    [[ $# == 1 ]] || fail 'install 不接受位置参数'
    : "${CONTROLLER_IMAGE:?请设置按 digest 固定的 CONTROLLER_IMAGE}"
    : "${SLS_PROJECT:?请设置 SLS_PROJECT}"
    : "${SLS_LOGSTORE:?请设置 SLS_LOGSTORE}"
    [[ "$CONTROLLER_IMAGE" =~ ^[a-z0-9][a-z0-9.:-]*/[a-z0-9][a-z0-9./_-]*@sha256:[0-9a-f]{64}$ ]] ||
      fail 'CONTROLLER_IMAGE 必须为完整的 registry/repo@sha256:digest'
    need helm
    connect
    "${k[@]}" get crd "$PIPELINES" >/dev/null
    releases=$("${h[@]}" list -n "$SYSTEM" --all --filter "^$RELEASE$" -o json)
    args=()
    values_args=()
    if jq -e --arg release "$RELEASE" 'any(.[]; .name == $release)' <<< "$releases" >/dev/null; then
      args+=(--reuse-values)
    fi
    if [[ -n ${PLATFORM_VALUES:-} ]]; then
      [[ -f "$PLATFORM_VALUES" ]] || fail '找不到 PLATFORM_VALUES'
      values_args+=(-f "$PLATFORM_VALUES")
    fi
    "${h[@]}" template "$RELEASE" "$SOURCE/charts/crolord-logpolicy" -n "$SYSTEM" \
      "${values_args[@]}" --set-string "controllerImage=$CONTROLLER_IMAGE" \
      --set-string "defaults.project=$SLS_PROJECT" --set-string "defaults.logstore=$SLS_LOGSTORE" >/dev/null
    "${k[@]}" apply --server-side --dry-run=server -f "$SOURCE/deploy/crd.yaml"
    "${k[@]}" apply --server-side -f "$SOURCE/deploy/crd.yaml"
    "${k[@]}" wait --for=condition=Established "crd/$POLICY" --timeout=60s
    "${h[@]}" upgrade --install "$RELEASE" "$SOURCE/charts/crolord-logpolicy" --namespace "$SYSTEM" \
      --create-namespace --skip-crds --atomic --timeout 10m "${args[@]}" "${values_args[@]}" \
      --set-string "controllerImage=$CONTROLLER_IMAGE" --set-string "defaults.project=$SLS_PROJECT" \
      --set-string "defaults.logstore=$SLS_LOGSTORE"
    "${k[@]}" -n "$SYSTEM" rollout status "deployment/$RELEASE" --timeout=120s
    "${k[@]}" -n "$SYSTEM" get "lease/$RELEASE" -o 'custom-columns=NAME:.metadata.name,HOLDER:.spec.holderIdentity'
    ;;
  check)
    shift
    connect
    check "$@"
    ;;
  attach)
    [[ $# == 4 && -f $4 ]] || fail '用法 deploy.sh attach NAMESPACE RELEASE VALUES.yaml'
    need helm
    connect
    "${h[@]}" upgrade --install "$3" "$SOURCE/charts/attach" --namespace "$2" --values "$4"
    ;;
  verify)
    [[ $# == 3 ]] || fail '用法 deploy.sh verify NAMESPACE POLICY_NAME'
    connect
    "${k[@]}" -n "$2" wait --for=condition=Ready "$POLICY/$3" --timeout=8m
    obj=$("${k[@]}" -n "$2" get "$POLICY/$3" -o json)
    app=$(jq -er '
      select(.metadata.generation == .status.observedGeneration) |
      select([.status.conditions[] | select(.status == "True") | .type] |
        index("Ready") != null and index("StorageReady") != null and
        index("PipelinesReady") != null and index("TemplateApplied") != null) |
      .spec.targetRef.name' <<< "$obj")
    deployment=$("${k[@]}" -n "$2" get "deployment/$app" -o json)
    jq -e --arg uid "$(jq -er '.status.workloadUID' <<< "$obj")" '
      .metadata.uid == $uid' <<< "$deployment" >/dev/null || fail 'LogPolicy 指向的 Deployment UID 已变化'
    "${k[@]}" -n "$2" rollout status "deployment/$app" --timeout=3m
    uid=$(jq -er '.metadata.uid' <<< "$obj")
    "${k[@]}" get "$PIPELINES" -o json |
      jq -er --arg uid "$uid" --arg endpoint "$REGION-intranet.log.aliyuncs.com" '
      [.items[] | select(.metadata.annotations["logging.crolord.roliyal.com/policy-uid"] == $uid)] as $rules |
      if ($rules | length) == 0 or any($rules[]; .status.success != true or
        .spec.config.flushers[0].Endpoint != $endpoint)
      then error("采集规则未确认或输出端点不匹配")
      else $rules[] | [.metadata.name, .spec.project.name, .spec.config.flushers[0].Logstore,
        .spec.config.flushers[0].Endpoint, (.status.success | tostring)] | @tsv end'
    "${k[@]}" -n "$2" get pods -o wide
    ;;
  help|-h|--help)
    usage
    ;;
  *)
    usage >&2
    exit 2
    ;;
esac
