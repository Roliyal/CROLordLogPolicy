#!/usr/bin/env bash
# Run from a trusted administrative terminal. Read verifier evidence from stdin.
set -euo pipefail

fail() {
    printf 'ACK memory logs attestation: %s\n' "$*" >&2
    exit 1
}

[[ $# == 2 || ( $# == 3 && ${3:-} == --shared ) ]] ||
    fail 'usage: attest-node.sh KUBECONFIG_CONTEXT NODE_NAME [--shared] < evidence.json'
context=$1
node_name=$2
mode=${3:-}
[[ -n "$context" && "$node_name" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ && ${#node_name} -le 253 ]] ||
    fail 'context and valid node name required'
command -v kubectl >/dev/null && command -v jq >/dev/null || fail 'requires kubectl and jq'

proof=$(cat)
if ! fields=$(jq -e -r -s '
    if length != 1 then error("expected exactly one evidence object") else .[0] end
    | select(.schemaVersion == 1 and .criPath == "/var/log/pods" and .swapDisabled == true
      and (.bootID | type == "string" and test("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$"))
      and (.cachePath | type == "string" and test("^/var/(lib|log)/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$")
        and (split("/") | all(. != "." and . != "..")))
      and ([.cri, .cache] | all(.filesystem == "tmpfs" and (.bytes | type == "number" and . > 0)
        and (.inodes | type == "number" and . > 0))))
    | [.bootID, .cachePath] | @tsv
' <<<"$proof"); then
    fail 'invalid tmpfs verification evidence'
fi
IFS=$'\t' read -r boot_id cache_path <<<"$fields"

verified_label=sls-logs.node-restriction.kubernetes.io/verified
shared_label=sls-logs.node-restriction.kubernetes.io/shared-node
pool_label=memorylogs.example.com/pool
boot_annotation=memorylogs.example.com/boot-id
cache_annotation=memorylogs.example.com/cache-path
taint_key=memorylogs.example.com/ram-logs

shared_value=
if [[ "$mode" == --shared ]]; then
    command -v sha256sum >/dev/null || fail 'shared attestation requires sha256sum'
    node_digest=$(printf '%s' "$node_name" | sha256sum)
    shared_value=shared-${node_digest:0:20}
fi

node_json=$(kubectl --context "$context" get node "$node_name" -o json)
if ! revision=$(jq -e -r --arg boot "$boot_id" --arg name "$node_name" '
    select(.metadata.name == $name and .status.nodeInfo.bootID == $boot
      and .status.nodeInfo.operatingSystem == "linux"
      and any(.status.conditions[]?; .type == "Ready" and .status == "True"))
    | .metadata.resourceVersion | select(type == "string" and length > 0)
' <<<"$node_json"); then
    fail 'node must be Ready Linux on the observed boot'
fi

if [[ "$mode" == --shared ]]; then
    jq -e --arg taint "$taint_key" --arg pool "$pool_label" \
        --arg label "$shared_label" --arg value "$shared_value" \
        --arg verified "$verified_label" '
        (.metadata.labels // {}) as $labels
        | all(.spec.taints[]?; .key != $taint)
          and (($labels | has($pool) | not) or $labels[$pool] == "shared")
          and (($labels | has($label) | not) or $labels[$label] == $value)
          and (($labels | has($verified) | not) or $labels[$verified] == "true")
    ' <<<"$node_json" >/dev/null ||
        fail 'shared node must have no memory-log taint, and existing pool and verification labels must agree'
else
    jq -e --arg taint "$taint_key" '
        any(.spec.taints[]?; .key == $taint and .value == "required" and .effect == "NoSchedule")
    ' <<<"$node_json" >/dev/null || fail 'node must carry the dedicated NoSchedule taint'
fi

patch=$(jq -c -n --arg revision "$revision" --arg label "$verified_label" \
    --arg bootKey "$boot_annotation" --arg boot "$boot_id" --arg cacheKey "$cache_annotation" --arg cache "$cache_path" \
    --arg pool "$pool_label" --arg shared "$shared_label" --arg value "$shared_value" '
    {metadata: {resourceVersion: $revision, labels: {($label): "true"}, annotations: {($bootKey): $boot, ($cacheKey): $cache}}}
    | if $value == "" then . else .metadata.labels += {($pool): "shared", ($shared): $value} end
')
kubectl --context "$context" patch node "$node_name" --type=merge --patch "$patch"
