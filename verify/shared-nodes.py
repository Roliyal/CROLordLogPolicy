#!/usr/bin/env python3
"""在指定 ACK context 上验收一条 sharedNodes 策略和两个测试副本。"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import sys
import time
import uuid


REGION = "us-west-1"
RELEASE = "crolord-logpolicy"
BOOT_LEASE = "crolord-existing-node-maintenance"
BINDING = "logging.crolord.roliyal.com/shared-nodes"
READY_CONDITIONS = ("StorageReady", "PipelinesReady", "TemplateApplied", "Ready")
PROOF = "logging.crolord.roliyal.com/ds-files-boot-id"
PROOF_OWNER = "logging.crolord.roliyal.com/ds-files-proof-probe"
FILE_DIR = "/var/log/crolord-pilot"
FILE_NAME = "app.log"
FILE_PATH = FILE_DIR + "/" + FILE_NAME
INITIAL_VOLUME = "pilot-files"
MANAGED_VOLUME = "crolord-log-file-0"
FILE_SPEC = {"container": "emit", "directory": FILE_DIR, "pattern": FILE_NAME, "sizeLimit": "8Mi"}
CHECK_FILE = 'test "$(stat -f -c %T -- "$1")" = tmpfs; grep -Fx -- "$2" "$1" >/dev/null'
EMIT_FILES = r'''awk '$5 == "/var/log/crolord-pilot" && / - tmpfs / { ok=1 } END { exit !ok }' /proc/self/mountinfo
suffix=$(printf '%s' "$POD_UID" | tr -d '-')
path=/var/log/crolord-pilot/app.log
if [ -z "$CROLORD_POLICY" ]; then
    printf '%svisibility%s\n' "$CANARY_MARKER" "$suffix" > "$path"
else
    i=0
    while [ "$i" -lt 60 ]; do
        printf '%sstdout%s\n' "$CANARY_MARKER" "$suffix"
        printf '%sstderr%s\n' "$CANARY_MARKER" "$suffix" >&2
        printf '%sfile%s\n' "$CANARY_MARKER" "$suffix" >> "$path"
        i=$((i + 1))
        sleep 10
    done
fi
while :; do sleep 30; done
'''


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def log(message):
    print(message, flush=True)


def connect(args):
    require(args.context, "请传入 --context 或设置 ACK_CONTEXT")
    k = ["kubectl", "--context", args.context, "--request-timeout=15s"]
    h = ["helm", "--kube-context", args.context]
    if args.kubeconfig:
        file = args.kubeconfig.expanduser()
        require(file.is_file(), "找不到 kubeconfig " + str(file))
        k += ["--kubeconfig", str(file)]
        h += ["--kubeconfig", str(file)]
    return k, h


def live_release(c, h):
    command = h + ["list", "-n", c.SYSTEM_NAMESPACE, "--filter", "^" + RELEASE + "$", "-o", "json"]
    releases = json.loads(c._run(command, "读取已部署的 Helm Release"))
    require(isinstance(releases, list) and len(releases) == 1 and releases[0]["status"] == "deployed"
            and releases[0]["chart"] == RELEASE + "-0.3.8", "目标 0.3.8 Release 未处于 deployed")
    return releases[0]["revision"]


def worker_boots(c, k, nodes):
    boots = {node: c._boot_after_attestation(k, node, region=REGION) for node in nodes}
    hosts = {c._get(k, "node", node)["metadata"]["labels"].get("kubernetes.io/hostname") for node in nodes}
    require(None not in hosts and "" not in hosts and len(hosts) == len(nodes),
            "两台 Worker 缺少各自独立的 kubernetes.io/hostname")
    return boots


def deployment(c, namespace, run, nodes, image, files=False):
    obj = c._deployment(namespace, nodes[0], run, image)
    obj["spec"]["replicas"] = len(nodes)
    pod = obj["spec"]["template"]["spec"]
    del pod["nodeSelector"][c.SHARED_LABEL]
    pod["nodeSelector"]["kubernetes.io/os"] = "linux"
    pod["affinity"] = {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {
        "nodeSelectorTerms": [
            {"matchFields": [{"key": "metadata.name", "operator": "In", "values": [node]}]}
            for node in nodes
        ]
    }}}
    # Count each ReplicaSet revision independently so its initial placement and
    # the replacement rollout both require one replica per hostname.
    pod["topologySpreadConstraints"] = [{
        "maxSkew": 1, "minDomains": len(nodes), "topologyKey": "kubernetes.io/hostname",
        "whenUnsatisfiable": "DoNotSchedule", "nodeAffinityPolicy": "Honor", "nodeTaintsPolicy": "Honor",
        "labelSelector": {"matchLabels": {c.RUN_LABEL: run}}, "matchLabelKeys": ["pod-template-hash"],
    }]
    if files:
        pod["securityContext"]["fsGroup"] = 101
        pod["volumes"] = [{"name": INITIAL_VOLUME, "emptyDir": {"medium": "Memory", "sizeLimit": "8Mi"}}]
        emit, = pod["containers"]
        emit["command"] = ["/bin/sh", "-ec", EMIT_FILES]
        emit["volumeMounts"] = [{"name": INITIAL_VOLUME, "mountPath": FILE_DIR}]
        emit["readinessProbe"] = {"exec": {"command": ["/bin/sh", "-ec", 'test -s "$1"', "_", FILE_PATH]},
                                  "periodSeconds": 3}
    return obj


def attach_policy(c, k, chart, namespace, run, nodes, files=False):
    args = ["helm", "template", c.APP, str(chart), "-n", namespace,
            "--set-string", "workload=" + c.APP,
            "--set-string", "sharedNodes={" + ",".join(nodes) + "}"]
    expected_files = [FILE_SPEC] if files else []
    if files:
        args += ["--set-json", "files=" + json.dumps(expected_files, separators=(",", ":"))]
    rendered = c._run(args, "渲染 0.3.8 attach Chart")
    policy = c._object(c._run(k + ["create", "--dry-run=client", "--validate=strict", "-f", "-", "-o", "json"],
                              "解析临时 LogPolicy", rendered), "解析 attach Chart")
    meta, spec = policy["metadata"], policy["spec"]
    require(policy["kind"] == "LogPolicy" and meta["name"] == c.APP and meta["namespace"] == namespace
            and c.SHARED_ANNOTATION not in meta.get("annotations", {})
            and sorted(spec.get("sharedNodes") or []) == sorted(nodes) and spec["mode"] == "DaemonSet"
            and spec["targetRef"] == {"kind": "Deployment", "name": c.APP}
            and (spec.get("files") or []) == expected_files,
            "attach Chart 未渲染出预期双节点策略")
    meta.setdefault("labels", {})[c.RUN_LABEL] = run
    return c._create(k, policy)


def controlled_by(obj, kind, name, uid):
    return any(ref.get("controller") and (ref["kind"], ref["name"], ref["uid"]) == (kind, name, uid)
               for ref in obj["metadata"].get("ownerReferences", []))


def ready_pods(c, scope, run, owner_uid, nodes, identity=""):
    selector = c.RUN_LABEL + "=" + run
    if identity:
        selector += "," + c.POLICY_LABEL + "=" + identity
    pods = c._get(scope, "pods", extra=("-l", selector))["items"]
    live = [pod for pod in pods if not pod["metadata"].get("deletionTimestamp")]
    if (len(live) != len(nodes)
            or {pod["spec"].get("nodeName") for pod in live} != set(nodes)
            or any(pod.get("status", {}).get("phase") != "Running"
                   or c._ready(pod).get("status") != "True" for pod in live)):
        return {}
    owners = c._get(scope, "replicasets", extra=("-l", c.RUN_LABEL + "=" + run))["items"]
    ready_sets = [item for item in owners if controlled_by(item, "Deployment", c.APP, owner_uid)
                  and all(controlled_by(pod, "ReplicaSet", item["metadata"]["name"], item["metadata"]["uid"])
                          for pod in live)]
    if len(ready_sets) != 1:
        return {}
    return {pod["spec"]["nodeName"]: pod["metadata"] for pod in live}


def wait_ready(c, scope, run, dep_uid, policy_uid, identity, timeout, nodes):
    deadline = time.monotonic() + timeout
    message = "等待 Controller 协调"
    while time.monotonic() < deadline:
        policy = c._get(scope, c.POLICY, c.APP)
        status = policy.get("status", {})
        require(policy["metadata"]["uid"] == policy_uid
                and sorted(policy["spec"].get("sharedNodes") or []) == sorted(nodes),
                "临时策略的 UID 或节点列表发生变化")
        condition = c._ready(policy)
        message = condition.get("message") or condition.get("reason") or message
        if (status.get("observedGeneration") == policy["metadata"]["generation"]
                and status.get("workloadUID") == dep_uid
                and all(c._ready(policy, kind).get("status") == "True" for kind in READY_CONDITIONS)):
            pods = ready_pods(c, scope, run, dep_uid, nodes, identity)
            if pods:
                return pods
            message = "等待同一新 ReplicaSet 的两个 Ready Pod 分布到指定 Worker"
        time.sleep(4)
    raise RuntimeError("双节点 LogPolicy 或 rollout 未就绪 · " + message)


def verify_binding(c, scope, dep_uid, policy_uid, identity, nodes):
    obj = c._get(scope, "deployment", c.APP)
    spec = obj["spec"]
    meta = spec["template"]["metadata"]
    require(obj["metadata"]["uid"] == dep_uid and spec["replicas"] == len(nodes)
            and meta["annotations"].get(c.POLICY_UID) == policy_uid
            and meta["annotations"].get(BINDING) == ",".join(sorted(nodes))
            and meta["labels"].get(c.POLICY_LABEL) == identity,
            "Controller 未在原 Deployment 上写入双节点策略绑定")
    term_path = spec["template"]["spec"]["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
    matched = set()
    for term in term_path["nodeSelectorTerms"]:
        names = [entry["values"][0] for entry in term.get("matchFields", [])
                 if entry["key"] == "metadata.name" and entry["operator"] == "In" and len(entry["values"]) == 1]
        require(len(names) == 1 and names[0] in nodes, "Deployment 含范围超出目标 Worker 的调度条件")
        node = names[0]
        label_value = "shared-" + hashlib.sha256(node.encode()).hexdigest()[:20]
        require({"key": c.SHARED_LABEL, "operator": "In", "values": [label_value]}
                in term.get("matchExpressions", []), "双节点调度条件缺少共享节点身份约束 " + node)
        matched.add(node)
    require(matched == set(nodes), "Deployment 未覆盖两台共享 Worker")


def file_marker(run, pod, kind):
    return "crolord" + run + kind + pod["uid"].replace("-", "")


def verify_tmpfs(c, k, scope, node, meta, volume, marker):
    uid, name = meta["uid"], meta["name"]
    require(re.fullmatch(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", uid), "无法核对测试 Pod UID")
    pod = c._get(scope, "pod", name)
    spec = pod["spec"]
    require(pod["metadata"]["uid"] == uid and spec.get("nodeName") == node and not pod["metadata"].get("deletionTimestamp"),
            "文件探针 Pod 或目标节点发生变化 · " + name)
    emit, = [entry for entry in spec["containers"] if entry["name"] == "emit"]
    mounts = [item for item in emit["volumeMounts"] if item["name"] == volume and item["mountPath"] == FILE_DIR
              and not item.get("readOnly") and not item.get("subPath") and not item.get("subPathExpr")]
    volumes = [item for item in spec["volumes"] if item["name"] == volume]
    require(len(mounts) == len(volumes) == 1 and volumes[0].get("emptyDir") == {"medium": "Memory", "sizeLimit": "8Mi"},
            "应用 Pod 不是预期的 8 MiB Memory emptyDir · " + name)
    c._run(scope + ["exec", name, "-c", "emit", "--", "sh", "-ec", CHECK_FILE, "_", FILE_PATH, marker],
           "核对应用容器的 tmpfs 和文件标记 · " + node)

    collectors = k + ["-n", "kube-system"]
    ds = c._get(collectors, "daemonset", "loongcollector-ds")
    current = c._get(collectors, "pods", extra=("--field-selector", "spec.nodeName=" + node))["items"]
    ready = [item for item in current if item["spec"].get("nodeName") == node
             and controlled_by(item, "DaemonSet", ds["metadata"]["name"], ds["metadata"]["uid"])
             and not item["metadata"].get("deletionTimestamp") and c._ready(item).get("status") == "True"]
    require(len(ready) == 1, "找不到同节点唯一 Ready LoongCollector · " + node)
    path = "/logtail_host/var/lib/kubelet/pods/{}/volumes/kubernetes.io~empty-dir/{}/{}".format(uid, volume, FILE_NAME)
    c._run(collectors + ["exec", ready[0]["metadata"]["name"], "-c", "loongcollector",
                         "--", "sh", "-ec", CHECK_FILE, "_", path, marker],
           "核对同节点 LoongCollector 可读取 tmpfs 文件 · " + node)


def no_other_file_policy(c, k, nodes):
    if not nodes:
        return
    for policy in c._get(k, c.POLICY, extra=("-A",))["items"]:
        meta, spec = policy["metadata"], policy["spec"]
        if meta.get("deletionTimestamp") or spec.get("mode", "DaemonSet") != "DaemonSet" or not spec.get("files"):
            continue
        shared = set(spec.get("sharedNodes") or [])
        shared.add(meta.get("annotations", {}).get(c.SHARED_ANNOTATION))
        require(not shared.intersection(nodes), "已有文件策略可能使用本次临时证明 · {}/{}".format(meta["namespace"], meta["name"]))


def patch_proof(c, k, node, annotations):
    meta = node["metadata"]
    body = {"metadata": {"resourceVersion": meta["resourceVersion"], "annotations": annotations}}
    c._run(k + ["patch", "node", meta["name"], "--type=merge", "--patch", json.dumps(body)],
           "更新本次文件验证注解 · " + meta["name"])


def file_proofs(c, k, boots, run, changed):
    missing = {}
    for node, boot in boots.items():
        obj = c._get(k, "node", node)
        meta = obj["metadata"]
        annotations = meta.get("annotations", {})
        require(obj["status"]["nodeInfo"]["bootID"] == boot and annotations.get(c.BOOT_ANNOTATION) == boot,
                "节点启动或存储证明发生变化 · " + node)
        require(PROOF_OWNER not in annotations, "发现上次验收的临时文件证明 · " + node)
        prior = annotations.get(PROOF)
        if prior != boot:
            missing[node] = (obj, prior)

    no_other_file_policy(c, k, missing)
    for node, (obj, prior) in missing.items():
        boot = boots[node]
        # A timed-out patch might still be committed. Mark intent before the call.
        changed[node] = (obj["metadata"]["uid"], boot, prior)
        patch_proof(c, k, obj, {PROOF: boot, PROOF_OWNER: run})
    no_other_file_policy(c, k, missing)


def finish_proof(c, k, name, run, change, keep=False):
    uid, boot, prior = change
    for attempt in range(4):
        try:
            current = c._get(k, "node", name)
            meta = current["metadata"]
            annotations = meta.get("annotations", {})
            require(meta["uid"] == uid, "验收节点已被替换 · " + name)
            if annotations.get(PROOF_OWNER) != run:
                require(annotations.get(PROOF_OWNER) is None and annotations.get(PROOF) == (boot if keep else prior),
                        "验收节点的文件证明已被并行更新 · " + name)
                return
            patch = {PROOF_OWNER: None}
            unchanged = annotations.get(PROOF) == boot
            current_boot = current.get("status", {}).get("nodeInfo", {}).get("bootID")
            still_current = current_boot == boot and annotations.get(c.BOOT_ANNOTATION) == boot
            if unchanged:
                if not keep or not still_current:
                    patch[PROOF] = prior
            patch_proof(c, k, current, patch)
        except RuntimeError:
            if attempt == 3:
                raise
            time.sleep(1)
            continue
        require(unchanged, "验收节点的文件证明已被并行更新，保留当前值 · " + name)
        require(not keep or still_current, "保留文件证明前节点已重启或存储证明已变化 · " + name)
        return


def verify_pipeline(c, k, namespace, uid, identity, destination, file_input=False):
    rule = c._get(k, c.RULE, identity + ("-file-0" if file_input else "-stdio"))
    spec = rule["spec"]
    inputs, outputs = spec["config"]["inputs"], spec["config"]["flushers"]
    require(len(inputs) == len(outputs) == 1, "临时采集规则输入或输出数量与预期不符")
    source, output = inputs[0], outputs[0]
    filters = source.get("ContainerFilters", {})
    if file_input:
        expected_source = (source["Type"] == "input_file" and source.get("EnableContainerDiscovery") is True
                           and source.get("FilePaths") == [FILE_PATH] and filters.get("K8sContainerRegex") == "^emit$")
    else:
        expected_source = (source["Type"] == "input_container_stdio" and source.get("IgnoringStdout") is False
                           and source.get("IgnoringStderr") is False)
    require(rule["metadata"]["annotations"].get(c.POLICY_UID) == uid
            and rule.get("status", {}).get("success") is True
            and spec["project"]["name"] == destination[0]
            and expected_source
            and filters.get("K8sNamespaceRegex") == "^" + namespace + "$"
            and filters.get("IncludeK8sLabel", {}).get(c.POLICY_LABEL) == identity
            and output["Type"] == "flusher_sls" and output["Logstore"] == destination[1]
            and output["Endpoint"] == REGION + "-intranet.log.aliyuncs.com",
            "临时采集规则的归属、输入、过滤条件或 SLS 内网输出未通过核验")


def verify_delivery(c, scope, cli, profile, endpoint, run, pods, start, timeout, destination, files=False):
    markers = {node: {
        stream: file_marker(run, meta, stream)
        for stream in (("stdout", "stderr", "file") if files else ("stdout", "stderr"))
    } for node, meta in pods.items()}
    local = set()
    pending = {value for streams in markers.values() for value in streams.values()}
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        for node, meta in pods.items():
            expected = set(markers[node].values())
            if expected <= local:
                continue
            data = c._run(scope + ["logs", meta["name"], "-c", "emit", "--tail=160"], "读取测试 Pod 原生日志")
            lines = set(data.splitlines())
            if files:
                marker = markers[node]["file"]
                require(marker not in lines, "文件标记出现在标准流中 · " + node)
                # The caller already checked this marker through both tmpfs mounts.
                local.add(marker)
            local.update(expected.intersection(lines))
        query = sorted(pending.intersection(local))
        if query:
            try:
                pending.difference_update(c._query(cli, profile, destination, query, start, endpoint, region=REGION))
            except (c.IncompleteQuery, c.TransportError):
                pass
        if not pending:
            return
        time.sleep(6)
    missing = [node + " " + stream + ("（Pod 已生成）" if marker in local else "（Pod 未核对到）")
               for node, streams in markers.items() for stream, marker in streams.items() if marker in pending]
    raise RuntimeError("SLS 尚未确认 · " + "、".join(missing))


def cleanup_files(c, k, namespace, run, uid):
    ns = c._get_if_present(k, "namespace", namespace)
    if ns:
        require(ns["metadata"].get("labels", {}).get(c.RUN_LABEL) == run, "测试命名空间归属发生变化")
        scope = k + ["-n", namespace]
        policy = c._get_if_present(scope, c.POLICY, c.APP)
        if policy:
            meta = policy["metadata"]
            require(meta.get("labels", {}).get(c.RUN_LABEL) == run and (uid is None or meta["uid"] == uid),
                    "测试 LogPolicy 归属发生变化")
            uid = meta["uid"]
            path = "/apis/logging.crolord.roliyal.com/v1alpha1/namespaces/{}/logpolicies/{}".format(namespace, c.APP)
            c._delete_uid(k, path, policy)
            c._wait_deleted(scope, c.POLICY, c.APP, uid)
    failures = []
    if uid:
        identity = "crolord-lp-" + hashlib.sha256(uid.encode()).hexdigest()[:20]
        for suffix in ("-stdio", "-file-0"):
            name = identity + suffix
            try:
                rule = c._get_if_present(k, c.RULE, name)
                if rule:
                    meta = rule["metadata"]
                    require(meta.get("annotations", {}).get(c.POLICY_UID) == uid, "测试采集规则归属发生变化")
                    path = "/apis/telemetry.alibabacloud.com/v1alpha1/clusteraliyunpipelineconfigs/" + name
                    c._delete_uid(k, path, rule)
                    c._wait_deleted(k, c.RULE, name, meta["uid"])
            except (RuntimeError, ValueError, KeyError) as error:
                failures.append("采集规则 " + name + " · " + str(error))
    if ns:
        try:
            c._delete_uid(k, "/api/v1/namespaces/" + namespace, ns)
            c._wait_deleted(k, "namespace", namespace, ns["metadata"]["uid"], timeout=90)
        except (RuntimeError, ValueError, KeyError) as error:
            failures.append("命名空间 " + namespace + " · " + str(error))
    require(not failures, "\n".join(failures))


def probe(c, k, cli, args, endpoint, boots, destination):
    run = uuid.uuid4().hex
    ns = "crolord-shared-" + run
    scope = k + ["-n", ns]
    nodes = tuple(boots)
    files = args.files
    changed = {}
    uid = None
    log("创建独立测试命名空间 · " + ns)
    try:
        c._create(k, {"apiVersion": "v1", "kind": "Namespace", "metadata": c._metadata(ns, run)})
        owner = c._create(scope, deployment(c, ns, run, nodes, args.image, files))
        dep_uid = owner["metadata"]["uid"]
        c._run(scope + ["rollout", "status", "deployment/" + c.APP, "--timeout=120s", "--request-timeout=0"],
               "等待临时 Deployment", timeout=135)
        before = ready_pods(c, scope, run, dep_uid, nodes)
        require(before, "接入前未观察到一台 Worker 一个测试副本")
        log("接入前两台 Worker 各有一个 Ready 测试副本")
        if files:
            for node, meta in before.items():
                verify_tmpfs(c, k, scope, node, meta, INITIAL_VOLUME, file_marker(run, meta, "visibility"))
            file_proofs(c, k, boots, run, changed)
            log("已确认两台 LoongCollector 可读取本节点的测试内存卷")
        start = int(time.time()) - 120
        policy = attach_policy(c, scope, args.chart, ns, run, nodes, files)
        uid = policy["metadata"]["uid"]
        identity = "crolord-lp-" + hashlib.sha256(uid.encode()).hexdigest()[:20]
        pods = wait_ready(c, scope, run, dep_uid, uid, identity, args.timeout, nodes)
        require({p["uid"] for p in before.values()}.isdisjoint(p["uid"] for p in pods.values()),
                "仍在使用接入前的 Pod")
        verify_binding(c, scope, dep_uid, uid, identity, nodes)
        verify_pipeline(c, k, ns, uid, identity, destination)
        if files:
            verify_pipeline(c, k, ns, uid, identity, destination, file_input=True)
            for node, meta in pods.items():
                verify_tmpfs(c, k, scope, node, meta, MANAGED_VOLUME, file_marker(run, meta, "file"))
        log("同一条 sharedNodes 策略 Ready · 开始核对两台 Worker 的 SLS 标记")
        verify_delivery(c, scope, cli, args.profile, endpoint, run, pods, start, args.timeout, destination, files)
        confirmed = wait_ready(c, scope, run, dep_uid, uid, identity, 15, nodes)
        require(all(confirmed[node]["uid"] == pods[node]["uid"] for node in nodes)
                and worker_boots(c, k, nodes) == boots, "验收期间 Pod 或 Worker 启动 ID 发生变化")
        for node in nodes:
            streams = "stdout / stderr / tmpfs 文件" if files else "stdout / stderr"
            log("{} · {} · {} 均已到达 SLS".format(node, pods[node]["name"], streams))
    finally:
        previous = sys.exc_info()[1]
        failures = []
        try:
            if files:
                cleanup_files(c, k, ns, run, uid)
            else:
                c._cleanup(k, ns, run)
        except (RuntimeError, ValueError, KeyError) as error:
            failures.append("临时测试资源清理待核对 · {} · {}".format(ns, error))
        keep = args.record_file_proof and not failures and previous is None
        for node, change in changed.items():
            try:
                finish_proof(c, k, node, run, change, keep=keep)
            except (RuntimeError, ValueError, KeyError) as error:
                failures.append("临时文件证明恢复待核对 · {} · {}".format(node, error))
        if failures:
            if previous is None:
                raise RuntimeError("\n".join(failures))
            print("\n".join(failures), file=sys.stderr)
    log("临时测试资源已清理")
    if changed:
        log("保留了本次启动的文件可见性证明" if args.record_file_proof else "文件可见性证明已恢复")


def main():
    import canary as c

    root = Path(__file__).resolve().parents[1]
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--kubeconfig", type=Path, default=os.environ.get("KUBECONFIG"))
    parser.add_argument("--context", default=os.environ.get("ACK_CONTEXT"))
    parser.add_argument("--node", action="append", required=True, help="传入两次，指定不同的 Worker")
    parser.add_argument("--profile", help="SLS 查询使用的现有阿里云 CLI profile")
    parser.add_argument("--image", default=c.DEFAULT_IMAGE, help="测试镜像需提供 /bin/sh、awk、grep、stat")
    parser.add_argument("--chart", type=Path, default=root / "crolord-logpolicy-0.3.8/charts/attach")
    parser.add_argument("--timeout", type=int, default=300)
    parser.add_argument("--files", action="store_true", help="同时验证两台 Worker 的 tmpfs 文件采集")
    parser.add_argument("--record-file-proof", action="store_true", help="文件验收成功后保留当次启动的文件证明")
    args = parser.parse_args()
    require(30 <= args.timeout <= 1800, "--timeout 需在 30 到 1800 秒内")
    require(len(args.node) == len(set(args.node)) == 2
            and all(re.fullmatch(r"[a-z0-9][-a-z0-9.]{0,252}", name) for name in args.node),
            "请提供两个不同的有效 Worker 名称")
    require(args.files or not args.record_file_proof, "--record-file-proof 需要 --files")
    signal.signal(signal.SIGHUP, interrupted)
    signal.signal(signal.SIGTERM, interrupted)
    os.umask(0o077)
    local = Path.home() / ".local/aliyun-cli/bin/aliyun"
    cli = str(local) if os.access(local, os.X_OK) else shutil.which("aliyun")
    require(cli and shutil.which("kubectl") and shutil.which("helm"), "需要阿里云 CLI、kubectl 和 Helm")
    require(args.chart.is_file() or (args.chart / "Chart.yaml").is_file(), "找不到 attach Chart " + str(args.chart))

    k, h = connect(args)
    revision = live_release(c, h)
    boots = worker_boots(c, k, args.node)
    destination, endpoint = c._prepare_sls(k, cli, args.profile, None, None, region=REGION)
    lease = c._create(k, {
        "apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
        "metadata": {"name": BOOT_LEASE, "namespace": c.SYSTEM_NAMESPACE},
        "spec": {"holderIdentity": "shared-nodes-" + uuid.uuid4().hex},
    })
    try:
        probe(c, k, cli, args, endpoint, boots, destination)
    finally:
        previous = sys.exc_info()[1]
        try:
            c._delete_uid(k, "/apis/coordination.k8s.io/v1/namespaces/{}/leases/{}".format(
                c.SYSTEM_NAMESPACE, BOOT_LEASE), lease)
        except RuntimeError as error:
            if previous is None:
                raise
            print("维护锁清理待核对 · " + str(error), file=sys.stderr)
    require(live_release(c, h) == revision, "验收期间 Helm Release 版本发生变化")
    result = "双节点共享策略文件验收通过" if args.files else "双节点共享策略验收通过"
    log(result + " · {} / {}".format(*destination))


def interrupted(signum, _frame):
    raise SystemExit(128 + signum)


if __name__ == "__main__":
    try:
        main()
    except (OSError, RuntimeError, ValueError, KeyError) as error:
        sys.exit("操作停止 · " + str(error))
