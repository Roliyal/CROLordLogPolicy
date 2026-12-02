#!/usr/bin/env python3
"""Render the NGINX example and capture live ACK/SLS comparison evidence."""

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import sys
import time
import uuid


ROOT = Path(__file__).resolve().parent
NAMESPACE = "crolord-nginx-demo"
DEPLOYMENT = "nginx-demo"
POLICY = "nginx-logs"
REGION = "us-west-1"
SELECTOR = "app.kubernetes.io/name=crolord-nginx-demo"
DIRECTORY = "/var/log/nginx-demo"
STREAMS = ("stdout", "stderr", "file")


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def nodes():
    names = tuple(os.getenv(key, "") for key in ("NODE_A", "NODE_B"))
    dns = r"[a-z0-9](?:[-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9](?:[-a-z0-9]*[a-z0-9])?)*"
    require(len(set(names)) == 2 and all(len(name) <= 253 and re.fullmatch(dns, name) for name in names),
            "请设置 NODE_A 和 NODE_B 为两台不同的 Worker 名称")
    return names


def render(kind):
    a, b = nodes()
    manifest = ROOT / ("nginx.yaml" if kind == "before" else "logpolicy.yaml")
    return manifest.read_text(encoding="utf-8").replace(
        "NGINX_DEMO_WORKER_A", a).replace("NGINX_DEMO_WORKER_B", b)


def connect():
    context = os.getenv("ACK_CONTEXT")
    require(context and shutil.which("kubectl"), "需要 kubectl 和 ACK_CONTEXT")
    return ["kubectl", "--context", context, "--request-timeout=15s"]


def helper():
    # The example lives beside the bundle's existing SLS verification helpers.
    sys.path.insert(0, str(ROOT.parent / "verify"))
    import canary
    return canary


def owned_by(resource, kind, uid):
    return any(ref.get("controller") and ref["kind"] == kind and ref["uid"] == uid
               for ref in resource["metadata"].get("ownerReferences", []))


def pod_layout(pod):
    spec = pod["spec"]
    container, = [entry for entry in spec["containers"] if entry["name"] == "nginx"]
    mount, = [entry for entry in container["volumeMounts"] if entry["mountPath"] == DIRECTORY]
    volume, = [entry for entry in spec["volumes"] if entry["name"] == mount["name"]]
    return volume["name"], volume["emptyDir"].get("medium") or "Default", volume["emptyDir"].get("sizeLimit")


def check_policy(c, scope, phase, deployment_uid):
    policy = c._get_if_present(scope, c.POLICY, POLICY)
    if phase == "before":
        require(policy is None, "基线阶段需要一个尚未创建本演示 LogPolicy 的命名空间")
        return None, None

    require(policy is not None, "尚未创建演示 LogPolicy")
    status = policy.get("status", {})
    conditions = {item["type"]: item["status"] for item in status.get("conditions", [])}
    require(status.get("observedGeneration") == policy["metadata"].get("generation")
            and status.get("workloadUID") == deployment_uid
            and all(conditions.get(key) == "True" for key in (
                "StorageReady", "PipelinesReady", "TemplateApplied", "Ready"))
            and status.get("resolvedSLS", {}).get("region") == REGION,
            "LogPolicy 尚未在当前 Deployment 上完成协调，先运行 deploy.sh verify")
    return policy["metadata"]["uid"], status["resolvedSLS"]


def request(c, pod_exec, stream, marker):
    url = f"http://127.0.0.1:8080/{stream}?marker={marker}"
    response = c._run(pod_exec + ["sh", "-ec", 'wget -S -O /dev/null -T 5 "$1" 2>&1', "_", url],
                      f"请求 NGINX /{stream}")
    require(re.search(r"^\s*HTTP/\d(?:\.\d)? 200(?:\s|$)", response, re.MULTILINE),
            f"NGINX /{stream} 未返回 HTTP 200")
    return {"stream": stream, "marker": marker, "path": f"/{stream}", "status": 200}


def capture(phase, baseline_path):
    c = helper()
    expected_nodes = set(nodes())
    scope = connect() + ["-n", NAMESPACE]
    deployment = c._get(scope, "deployment", DEPLOYMENT)
    deployment_uid = deployment["metadata"]["uid"]
    policy_uid, destination = check_policy(c, scope, phase, deployment_uid)
    replicasets = c._get(scope, "replicasets", extra=("-l", SELECTOR))["items"]
    owned_sets = {item["metadata"]["uid"] for item in replicasets
                  if owned_by(item, "Deployment", deployment_uid)}
    pods = [item for item in c._get(scope, "pods", extra=("-l", SELECTOR))["items"]
            if not item["metadata"].get("deletionTimestamp")
            and any(owned_by(item, "ReplicaSet", uid) for uid in owned_sets)]
    require(len(pods) == 2 and {pod["spec"].get("nodeName") for pod in pods} == expected_nodes
            and all(any(condition["type"] == "Ready" and condition["status"] == "True"
                        for condition in pod.get("status", {}).get("conditions", [])) for pod in pods),
            "需要两台指定 Worker 各有一个 Ready 的 NGINX Pod，等滚动更新完成再试")

    if phase == "after":
        require(baseline_path, "after 需要 --baseline before.json")
        baseline = load_json(baseline_path)
        require(baseline.get("phase") == "before" and baseline.get("context") == os.environ["ACK_CONTEXT"]
                and baseline.get("deploymentUID") == deployment_uid
                and {pod["node"] for pod in baseline["pods"]} == expected_nodes
                and {pod["uid"] for pod in baseline["pods"]}.isdisjoint(
                    pod["metadata"]["uid"] for pod in pods),
                "基线必须来自同一个 Deployment，且两台 Worker 上的 Pod 均已替换")

    start = int(time.time()) - 120
    run_id = uuid.uuid4().hex
    evidence = []
    for position, pod in enumerate(sorted(pods, key=lambda item: item["spec"]["nodeName"]), start=1):
        meta = pod["metadata"]
        volume, medium, limit = pod_layout(pod)
        expected = ("nginx-logs", "Default") if phase == "before" else ("crolord-log-file-0", "Memory")
        require((volume, medium) == expected and limit == "16Mi"
                and meta.get("annotations", {}).get(c.POLICY_UID) == policy_uid,
                f"{meta['name']} 未使用 {phase} 阶段的模板")
        pod_exec = scope + ["exec", meta["name"], "-c", "nginx", "--"]
        filesystem = c._run(pod_exec + ["stat", "-f", "-c", "%T", DIRECTORY], "读取 NGINX 日志卷介质").strip()
        require(filesystem and (phase != "after" or filesystem == "tmpfs"), f"日志目录实测介质异常 {filesystem}")
        logs = [request(c, pod_exec, stream, f"crolordnginx{run_id}{position}{stream}") for stream in STREAMS]
        raw_streams = c._run(scope + ["logs", meta["name"], "-c", "nginx", "--tail=50"], "读取 NGINX 容器日志")
        require(all(row["marker"] in raw_streams.splitlines() for row in logs if row["stream"] != "file"),
                "kubectl logs 未查到本轮的两个标准流标记")
        c._run(pod_exec + ["grep", "-Fx", "--", logs[-1]["marker"], DIRECTORY + "/access.log"],
               "读取 NGINX 文件标记")
        evidence.append({"name": meta["name"], "uid": meta["uid"], "node": pod["spec"]["nodeName"],
                         "volume": volume, "medium": medium, "sizeLimit": limit, "filesystem": filesystem,
                         "requests": logs})
    return {"phase": phase, "context": os.environ["ACK_CONTEXT"], "namespace": NAMESPACE,
            "deployment": DEPLOYMENT, "deploymentUID": deployment_uid, "policyUID": policy_uid,
            "slsDestination": destination, "queryFrom": start, "pods": evidence}


def load_json(path):
    with Path(path).open(encoding="utf-8") as source:
        return json.load(source)


def sls(args):
    c = helper()
    evidence = load_json(args.evidence)
    phase = evidence["phase"]
    require(phase in ("before", "after") and evidence.get("context") == os.getenv("ACK_CONTEXT")
            and evidence.get("namespace") == NAMESPACE, "验收文件与当前 ACK_CONTEXT 或演示命名空间不符")
    rows = [{"pod": pod["name"], "node": pod["node"], "stream": item["stream"], "marker": item["marker"]}
            for pod in evidence["pods"] for item in pod["requests"]]
    markers = {row["marker"] for row in rows}
    start = evidence.get("queryFrom")
    require(len(rows) == len(markers) == 6 and all(re.fullmatch(r"crolordnginx[0-9a-f]{32}[12](stdout|stderr|file)",
                                                              str(marker)) for marker in markers)
            and isinstance(start, int) and 0 < start <= int(time.time()), "验收文件缺少本次的六个唯一标记或查询时间")
    local = Path.home() / ".local/aliyun-cli/bin/aliyun"
    aliyun = str(local) if os.access(local, os.X_OK) else shutil.which("aliyun")
    require(aliyun, "未找到阿里云 CLI")
    saved = evidence.get("slsDestination") or {}
    destination, endpoint = c._prepare_sls(connect(), aliyun, args.profile, saved.get("project"),
                                           saved.get("logstore"), region=REGION)
    timeout = args.timeout if args.timeout is not None else (60 if phase == "before" else 180)
    require(10 <= timeout <= 600, "SLS 等待秒数需介于 10 和 600")
    end = time.monotonic() + timeout
    latest = None
    observed = set()
    while True:
        try:
            observed.update(c._query(aliyun, args.profile, destination, sorted(markers), start, endpoint, region=REGION)
                            .intersection(markers))
            latest = int(time.time())
        except c.IncompleteQuery:
            pass
        if observed == markers or time.monotonic() >= end:
            break
        time.sleep(min(5, max(0, end - time.monotonic())))
    require(latest is not None, "观察期内没有取得完整的 SLS 查询响应")
    for row in rows:
        row["matched"] = row["marker"] in observed
    return {"phase": phase, "region": REGION, "project": destination[0], "logstore": destination[1],
            "queryEndpoint": endpoint, "queryFrom": start, "lastCompleteQueryAt": latest,
            "query": " OR ".join(f'"{marker}"' for marker in sorted(markers)),
            "matched": len(observed), "expected": len(markers), "rows": rows}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("render").add_argument("kind", choices=("before", "policy"))
    probe = sub.add_parser("probe")
    probe.add_argument("phase", choices=("before", "after"))
    probe.add_argument("--baseline", type=Path)
    verify = sub.add_parser("sls")
    verify.add_argument("evidence", type=Path)
    verify.add_argument("--profile", default=os.getenv("SLS_PROFILE"))
    verify.add_argument("--timeout", type=int)
    args = parser.parse_args()
    try:
        if args.command == "render":
            sys.stdout.write(render(args.kind))
            return 0
        if args.command == "probe":
            result = capture(args.phase, args.baseline)
        else:
            result = sls(args)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return int(args.command == "sls" and result["phase"] == "after" and result["matched"] != result["expected"])
    except (OSError, RuntimeError, ValueError, KeyError, TypeError) as error:
        parser.exit(1, f"{error}\n")


if __name__ == "__main__":
    sys.exit(main())
