"""Verify one shared node's native stdout/stderr delivery using LogPolicy 0.3.7."""

import hashlib
import json
import os
import re
import shlex
import subprocess
import sys
import time
import uuid

import cli_oauth


SLS_PLUGIN_ENV = "ALIBABA_CLOUD_CLI_PLUGIN_AUTO_INSTALL"
SLS_QUERY_TIMEOUT = 20
SYSTEM_NAMESPACE = "crolord-logpolicy-system"
POLICY = "logpolicies.logging.crolord.roliyal.com"
POLICY_LABEL = "logging.crolord.roliyal.com/policy"
POLICY_UID = "logging.crolord.roliyal.com/policy-uid"
SHARED_ANNOTATION = "logging.crolord.roliyal.com/shared-node"
SHARED_LABEL = "sls-logs.node-restriction.kubernetes.io/shared-node"
VERIFIED_LABEL = "sls-logs.node-restriction.kubernetes.io/verified"
BOOT_ANNOTATION = "memorylogs.example.com/boot-id"
RUN_LABEL = "logging.crolord.roliyal.com/migration-canary"
APP = "stream-check"
RULE = "clusteraliyunpipelineconfigs.telemetry.alibabacloud.com"
DEFAULT_IMAGE = "nginx:1.28-alpine"


class CanaryError(RuntimeError):
    pass


class IncompleteQuery(CanaryError):
    pass


class TransportError(CanaryError):
    pass


class SLSCommandUnavailable(CanaryError):
    pass


def _run(argv, action, body=None, timeout=25, env=None):
    try:
        if argv[1:3] == ["sls", "get-logs-v2"]:
            result = cli_oauth.run_read(argv, action, timeout=timeout, env=env)
        else:
            result = subprocess.run(
                argv, input=body, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                universal_newlines=True, timeout=timeout, check=False, env=env,
                stdin=subprocess.DEVNULL if body is None else None,
            )
    except subprocess.TimeoutExpired:
        raise TransportError("{}在 {} 秒内未完成".format(action, timeout)) from None
    except OSError as error:
        raise CanaryError("{}失败 ({})".format(action, type(error).__name__)) from None
    if result.returncode:
        # Cloud errors can contain encoded RAM diagnostics and identifiers.
        detail = result.stderr + "\n" + result.stdout
        reason = re.search(r"(?i)\b(ExplicitDeny|AccessDenied|Unauthorized|Forbidden|NotFound|"
                           r"InvalidAccessKeyId|SignatureNotMatch|SecurityTokenExpired|IndexNotExist|"
                           r"ProjectNotExist|LogStoreNotExist|NotAuthorized|AccessKeyIdNotExist)\b", detail)
        if not reason and argv[1:3] == ["sls", "get-logs-v2"] and re.search(
                r"(?i)(plugin\s+['\"]?(?:aliyun-cli-)?sls['\"]?[^\r\n]*\bnot installed\b|"
                r"\bunknown command\b[^\r\n]*\bget-logs-v2\b|"
                r"\bget-logs-v2\b[^\r\n]*\bnot a valid built-in command\b)", detail):
            raise SLSCommandUnavailable("当前 CLI 无法调用 SLS get-logs-v2")
        if not reason and re.search(r"(?i)\b(i/o timeout|context deadline exceeded|connection refused|"
                                    r"no such host|network is unreachable|TLS handshake timeout)\b", detail):
            raise TransportError("{}连接失败或超时".format(action))
        suffix = " / " + reason.group(1) if reason else ""
        raise CanaryError("{}失败 (退出码 {}{})".format(action, result.returncode, suffix))
    return result.stdout


def _object(raw, action):
    try:
        obj = json.loads(raw)
    except ValueError:
        obj = None
    if not isinstance(obj, dict):
        raise CanaryError("{}未返回有效 JSON 对象".format(action))
    return obj


def _get(k, kind, name=None, extra=()):
    target = [kind] + ([name] if name else [])
    action = "读取 " + "/".join(target)
    result = _run(k + ["get"] + target + list(extra) + ["-o", "json"], action)
    return _object(result, action)


def _get_if_present(k, kind, name):
    raw = _run(k + ["get", kind, name, "--ignore-not-found", "-o", "json"], "读取临时 " + kind)
    return _object(raw, kind) if raw.strip() else None


def _create(k, obj):
    action = "创建临时 " + obj["kind"]
    return _object(_run(k + ["create", "-f", "-", "-o", "json"], action, json.dumps(obj)), action)


def _delete_uid(k, path, obj):
    options = {"apiVersion": "v1", "kind": "DeleteOptions",
               "preconditions": {"uid": obj["metadata"]["uid"]}}
    _run(k + ["delete", "--raw", path, "-f", "-"], "按 UID 移除临时资源", json.dumps(options))


def _query(aliyun, profile, destination, markers, start, endpoint, *, region):
    project, logstore = destination
    query = " OR ".join('"' + marker + '"' for marker in markers)
    argv = [aliyun, "sls", "get-logs-v2", "--project", project, "--logstore", logstore,
            "--region", region, "--endpoint", endpoint,
            "--connect-timeout", "5", "--read-timeout", "10", "--from", str(start),
            "--to", str(int(time.time()) + 1), "--query", query,
            "--accept-encoding", "lz4", "--line", "100"]
    if profile:
        argv += ["--profile", profile]
    env = dict(os.environ, **{SLS_PLUGIN_ENV: "false"})
    action = "查询 SLS {}/{}（{}）".format(project, logstore, endpoint)
    try:
        output = _run(argv, action, timeout=SLS_QUERY_TIMEOUT, env=env)
    except SLSCommandUnavailable as error:
        raise CanaryError("{}。请用同一个 CLI 安装 SLS 插件 · {} plugin install --names sls".format(
            error, shlex.quote(aliyun))) from None
    response = _object(output, action)
    # The CLI examples use logs; the API uses data. The Go SDK also exposes flat progress/count with logs.
    row_keys = [key for key in ("logs", "data") if key in response]
    meta = response.get("meta")
    if "meta" not in response and row_keys == ["logs"]:
        meta = response
    progress = meta.get("progress") if isinstance(meta, dict) else None
    if progress == "Incomplete":
        raise IncompleteQuery("SLS 尚未完成本次查询")
    count = meta.get("count") if isinstance(meta, dict) else None
    if progress == "Complete" and len(row_keys) == 1:
        rows = response[row_keys[0]]
        if rows is None and type(count) is int and count == 0:
            return set()
        if isinstance(rows, list) and all(isinstance(row, dict) for row in rows):
            return {row["content"].rstrip("\r\n") for row in rows if isinstance(row.get("content"), str)}
    fields = ", ".join("{}={}".format(key, type(response[key]).__name__) for key in ("meta", "progress", *row_keys)
                       if key in response) or "未返回预期字段"
    raise CanaryError("SLS 查询响应未通过核验（{}，progress={}，count 类型={}）".format(
        fields, "Complete" if progress == "Complete" else "未识别", type(count).__name__))


def _check_policy_region(k, region):
    if (not isinstance(region, str) or len(region) > 50
            or not re.fullmatch(r"[a-z][a-z0-9]*(?:-[a-z0-9]+)+", region)):
        raise CanaryError("无法识别有效的 ACK 地域")
    crd = _get(k, "customresourcedefinition", POLICY)
    spec = crd.get("spec") or {}
    versions = [version for version in spec.get("versions", [])
                if version.get("name") == "v1alpha1" and version.get("served") is True]
    if len(versions) != 1:
        raise CanaryError("现有 LogPolicy CRD 未提供所需的 v1alpha1 API")
    schema = versions[0].get("schema", {}).get("openAPIV3Schema", {})
    for field in ("spec", "sls", "region"):
        schema = schema.get("properties", {}).get(field, {})
    supported = schema.get("enum")
    if (not isinstance(supported, list)
            or not all(isinstance(value, str) for value in supported)
            or region not in supported):
        raise CanaryError("现有 LogPolicy CRD 未声明支持 ACK 地域 {}".format(region))


def _prepare_sls(k, aliyun, profile, project, logstore, *, region):
    _check_policy_region(k, region)
    if bool(project) != bool(logstore):
        raise CanaryError("SLS Project 和 Logstore 需要同时指定")
    if not project:
        controller = _get(k + ["-n", SYSTEM_NAMESPACE], "deployment", "crolord-logpolicy")
        template = controller["spec"]["template"]["spec"]
        controller_region = template.get("nodeSelector", {}).get("topology.kubernetes.io/region")
        if controller_region and controller_region != region:
            raise CanaryError("现有控制器调度地域与 ACK 地域 {} 不一致".format(region))
        containers = template["containers"]
        destinations = [{item["name"]: item.get("value", "") for item in entry.get("env", [])}
                        for entry in containers]
        matching = [d for d in destinations if d.get("LOGPOLICY_DEFAULT_SLS_PROJECT")
                    and d.get("LOGPOLICY_DEFAULT_SLS_LOGSTORE")]
        if len(matching) != 1:
            raise CanaryError("无法从现有控制器读取唯一的 SLS 目的地")
        project = matching[0]["LOGPOLICY_DEFAULT_SLS_PROJECT"]
        logstore = matching[0]["LOGPOLICY_DEFAULT_SLS_LOGSTORE"]
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{1,61}[a-z0-9]", project):
        raise CanaryError("SLS Project 名称无效")
    if not re.fullmatch(r"[a-z0-9][a-z0-9_-]{0,61}[a-z0-9]", logstore):
        raise CanaryError("SLS Logstore 名称无效")
    destination = (project, logstore)

    marker = "crolordprobe" + uuid.uuid4().hex
    start = int(time.time()) - 60
    failures = []
    endpoints = tuple(region + suffix for suffix in
                      ("-intranet.log.aliyuncs.com", "-internal.log.aliyuncs.com", ".log.aliyuncs.com"))
    for endpoint in endpoints:
        try:
            for attempt in range(3):
                try:
                    _query(aliyun, profile, destination, (marker,), start, endpoint, region=region)
                except IncompleteQuery:
                    if attempt == 2:
                        raise
                    time.sleep(3)
                else:
                    return destination, endpoint
        except TransportError as error:
            failures.append(str(error))
    raise CanaryError("；".join(failures))


def preflight_sls(k, aliyun, profile, project=None, logstore=None, *, region):
    """Read platform defaults, verify search access and return (project, logstore)."""
    destination, _ = _prepare_sls(k, aliyun, profile, project, logstore, region=region)
    return destination


def _metadata(name, run, namespace=None):
    result = {"name": name, "labels": {RUN_LABEL: run}}
    if namespace:
        result["namespace"] = namespace
    return result


def _deployment(namespace, node, run, image):
    shared = "shared-" + hashlib.sha256(node.encode()).hexdigest()[:20]
    def field(env, value):
        return {"name": env, "valueFrom": {"fieldRef": {"fieldPath": value}}}

    emit = '''suffix=$(printf '%s' "$POD_UID" | tr -d '-')
while :; do
  if [ -n "$CROLORD_POLICY" ]; then
    printf '%sstdout%s\\n' "$CANARY_MARKER" "$suffix"
    printf '%sstderr%s\\n' "$CANARY_MARKER" "$suffix" >&2
  fi
  sleep 10
done
'''
    return {
        "apiVersion": "apps/v1", "kind": "Deployment", "metadata": _metadata(APP, run, namespace),
        "spec": {
            "replicas": 1, "selector": {"matchLabels": {RUN_LABEL: run}},
            "strategy": {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1}},
            "template": {"metadata": {"labels": {RUN_LABEL: run}}, "spec": {
                "automountServiceAccountToken": False, "terminationGracePeriodSeconds": 5,
                "nodeSelector": {SHARED_LABEL: shared, VERIFIED_LABEL: "true"},
                "securityContext": {"runAsNonRoot": True, "runAsUser": 101, "runAsGroup": 101,
                                    "seccompProfile": {"type": "RuntimeDefault"}},
                "containers": [{
                    "name": "emit", "image": image, "command": ["/bin/sh", "-ec", emit],
                    "env": [{"name": "CANARY_MARKER", "value": "crolord" + run},
                            field("POD_UID", "metadata.uid"),
                            field("CROLORD_POLICY", "metadata.labels['" + POLICY_LABEL + "']")],
                    "resources": {"requests": {"cpu": "5m", "memory": "16Mi"},
                                  "limits": {"cpu": "100m", "memory": "32Mi"}},
                    "securityContext": {"allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True,
                                        "capabilities": {"drop": ["ALL"]}},
                }],
            }},
        },
    }


def _policy(namespace, node, run, destination, *, region):
    meta = _metadata(APP, run, namespace)
    meta["annotations"] = {SHARED_ANNOTATION: node}
    project, logstore = destination
    return {"apiVersion": "logging.crolord.roliyal.com/v1alpha1", "kind": "LogPolicy", "metadata": meta,
            "spec": {"targetRef": {"kind": "Deployment", "name": APP}, "mode": "DaemonSet",
                     "sls": {"region": region, "project": project, "logstore": logstore}}}


def _ready(obj, kind="Ready"):
    return next((c for c in obj.get("status", {}).get("conditions", []) if c.get("type") == kind), {})


def _boot_after_attestation(k, node, *, region):
    current = _get(k, "node", node)
    meta = current["metadata"]
    boot = current.get("status", {}).get("nodeInfo", {}).get("bootID")
    shared = "shared-" + hashlib.sha256(node.encode()).hexdigest()[:20]
    if (not boot or meta.get("deletionTimestamp") or _ready(current).get("status") != "True"
            or current.get("spec", {}).get("unschedulable")
            or meta.get("labels", {}).get("topology.kubernetes.io/region") != region
            or meta.get("labels", {}).get("memorylogs.example.com/pool") != "shared"
            or meta.get("labels", {}).get(SHARED_LABEL) != shared
            or meta.get("labels", {}).get(VERIFIED_LABEL) != "true"
            or meta.get("annotations", {}).get(BOOT_ANNOTATION) != boot):
        raise CanaryError("节点需先完成当前 Boot ID 的存储核验并恢复调度：" + node)
    return boot


def _wait_pod(k, node, run, identity, deployment_uid, timeout):
    deadline = time.monotonic() + timeout
    why = "等待控制器核验"
    while time.monotonic() < deadline:
        policy = _get(k, POLICY, APP)
        condition = _ready(policy)
        why = condition.get("reason", why)
        status = policy.get("status", {})
        if (condition.get("status") == "True" and status.get("observedGeneration") == policy["metadata"]["generation"]
                and status.get("workloadUID") == deployment_uid):
            selector = RUN_LABEL + "=" + run + "," + POLICY_LABEL + "=" + identity
            pods = _get(k, "pods", extra=("-l", selector))["items"]
            live = [p for p in pods if p["spec"].get("nodeName") == node
                    and not p["metadata"].get("deletionTimestamp") and _ready(p).get("status") == "True"]
            if len(live) == 1:
                return live[0]["metadata"]
        time.sleep(4)
    raise CanaryError("{} 的临时 LogPolicy 超时（{}）".format(node, why))


def _wait_deleted(k, kind, name, uid, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        live = _get_if_present(k, kind, name)
        if not live or live["metadata"].get("uid") != uid:
            return
        time.sleep(2)
    raise CanaryError("临时资源仍在清理：{}/{}".format(kind, name))


def _cleanup(k, namespace, run):
    ns = _get_if_present(k, "namespace", namespace)
    if not ns:
        return
    if ns["metadata"].get("labels", {}).get(RUN_LABEL) != run:
        raise CanaryError("临时命名空间所有权发生变化")
    namespaced = k + ["-n", namespace]
    policy = _get_if_present(namespaced, POLICY, APP)
    if policy:
        meta = policy["metadata"]
        if meta.get("labels", {}).get(RUN_LABEL) != run:
            raise CanaryError("临时策略所有权发生变化")
        uid = meta["uid"]
        _delete_uid(k, "/apis/logging.crolord.roliyal.com/v1alpha1/namespaces/{}/logpolicies/{}".format(namespace, APP), policy)
        _wait_deleted(namespaced, POLICY, APP, uid)
        # Policy deletion does not remove the controller-created collection rule.
        rule_name = "crolord-lp-" + hashlib.sha256(uid.encode()).hexdigest()[:20] + "-stdio"
        rule = _get_if_present(k, RULE, rule_name)
        if rule:
            if rule["metadata"].get("annotations", {}).get(POLICY_UID) != uid:
                raise CanaryError("临时采集规则所有权发生变化")
            _delete_uid(k, "/apis/telemetry.alibabacloud.com/v1alpha1/clusteraliyunpipelineconfigs/" + rule_name, rule)
            _wait_deleted(k, RULE, rule_name, rule["metadata"]["uid"])
    _delete_uid(k, "/api/v1/namespaces/" + namespace, ns)
    _wait_deleted(k, "namespace", namespace, ns["metadata"]["uid"])


def verify_node(k, node, aliyun, profile, project=None, logstore=None, timeout=300, image=DEFAULT_IMAGE, *, region):
    """Confirm the same live Pod's stdout/stderr in both Kubernetes and SLS."""
    k = list(k)
    boot = _boot_after_attestation(k, node, region=region)
    destination, endpoint = _prepare_sls(k, aliyun, profile, project, logstore, region=region)
    run = uuid.uuid4().hex
    namespace = "crolord-verify-" + run
    scope = k + ["-n", namespace]
    print("{}：临时采集验证命名空间 {}".format(node, namespace), flush=True)
    try:
        _create(k, {"apiVersion": "v1", "kind": "Namespace", "metadata": _metadata(namespace, run)})
        deployment = _create(scope, _deployment(namespace, node, run, image))
        policy = _create(scope, _policy(namespace, node, run, destination, region=region))
        identity = "crolord-lp-" + hashlib.sha256(policy["metadata"]["uid"].encode()).hexdigest()[:20]
        start = int(time.time()) - 120
        pod = _wait_pod(scope, node, run, identity, deployment["metadata"]["uid"], timeout)
        markers = {"crolord" + run + stream + pod["uid"].replace("-", "") for stream in ("stdout", "stderr")}
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            logs = _run(scope + ["logs", pod["name"], "-c", "emit", "--tail=500"], "读取临时容器原生日志")
            if markers.issubset(logs.splitlines()):
                try:
                    found = _query(aliyun, profile, destination, sorted(markers), start, endpoint, region=region)
                except IncompleteQuery:
                    found = set()
                if markers.issubset(found):
                    active = _get(scope, "pod", pod["name"])
                    if (active["metadata"].get("uid") != pod["uid"] or active["spec"].get("nodeName") != node
                            or _ready(active).get("status") != "True"
                            or _boot_after_attestation(k, node, region=region) != boot):
                        raise CanaryError("节点或临时容器在日志验证期间发生重启或替换")
                    print("{}：原生日志和 SLS {}/{} 均查到 stdout、stderr 标记".format(node, *destination), flush=True)
                    return {"node": node, "bootID": boot, "project": destination[0], "logstore": destination[1],
                            "podUID": pod["uid"], "markers": sorted(markers)}
            time.sleep(5)
        raise CanaryError(node + " 未在时限内分别核实原生日志和 SLS 的 stdout、stderr 标记")
    finally:
        active_error = sys.exc_info()[1]
        try:
            _cleanup(k, namespace, run)
        except CanaryError as error:
            detail = "清理临时验证资源失败 ({})：{}".format(namespace, error)
            if active_error is None:
                raise CanaryError(detail) from None
            print(detail, file=sys.stderr, flush=True)
