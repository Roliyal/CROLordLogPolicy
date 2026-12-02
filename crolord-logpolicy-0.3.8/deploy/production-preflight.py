#!/usr/bin/env python3
"""Read-only ACK production placement and collector preflight."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import runpy
import subprocess
import sys


POOL = "memorylogs.example.com/pool"
VERIFIED = "sls-logs.node-restriction.kubernetes.io/verified"
BOOT = "memorylogs.example.com/boot-id"
CACHE = "memorylogs.example.com/cache-path"
AUTO_OWNER = "logging.crolord.roliyal.com/automatic-attestation"
TAINT = "memorylogs.example.com/ram-logs"
REGION = "topology.kubernetes.io/region"
SHARED = "logging.crolord.roliyal.com/shared-node"
DS_FILES = "logging.crolord.roliyal.com/ds-files-boot-id"
POLICY_UID = "logging.crolord.roliyal.com/policy-uid"
POLICY_LABEL = "logging.crolord.roliyal.com/policy"
REVISION = "deployment.kubernetes.io/revision"
GUARD_CONTRACT = "memorylogs.example.com/guard-contract"
GUARD_CONTAINER = "memorylogs.example.com/collector-container"
POLICY_RESOURCE = "logpolicies.logging.crolord.roliyal.com"


class CheckFailed(Exception):
    pass


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", required=True, help="explicit Kubernetes context")
    parser.add_argument("--kubeconfig", help="path to the target kubeconfig")
    parser.add_argument("--region", default="us-west-1", choices=("us-west-1",))
    parser.add_argument("--collector-namespace", default="kube-system")
    parser.add_argument("--collector-daemonset", default="loongcollector-ds")
    parser.add_argument("--collector-container", default="loongcollector")
    parser.add_argument("--namespace", help="application namespace")
    parser.add_argument("--policy", help="optional LogPolicy to check with its Deployment")
    parser.add_argument("--require-auto-attestation", action="store_true",
                        help="require active proof managed by the automatic attestor on each dedicated node")
    args = parser.parse_args()
    if bool(args.namespace) != bool(args.policy):
        parser.error("provide --namespace and --policy together")
    for name in (args.collector_namespace, args.collector_daemonset, args.collector_container, args.namespace, args.policy):
        if name and (len(name) > 253 or not re.fullmatch(r"[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?", name)):
            parser.error("invalid Kubernetes resource name")
    if not args.context.strip():
        parser.error("--context must identify the target cluster")
    return args


def metadata(obj):
    return obj.get("metadata") or {}


def ready(obj):
    return any(c.get("type") == "Ready" and c.get("status") == "True"
               for c in obj.get("status", {}).get("conditions", []))


def controller_owner(obj, kind, uid, name=None):
    return bool(uid) and any(
        ref.get("controller") is True and ref.get("kind") == kind and ref.get("uid") == uid
        and (name is None or ref.get("name") == name)
        for ref in metadata(obj).get("ownerReferences", [])
    )


def live_pod(pod):
    return (not metadata(pod).get("deletionTimestamp") and
            pod.get("status", {}).get("phase") == "Running" and ready(pod))


def get(args, resource, name=None, namespace=None):
    command = ["kubectl", "--context", args.context, "--request-timeout=20s"]
    if args.kubeconfig:
        command.extend(["--kubeconfig", args.kubeconfig])
    if namespace:
        command.extend(["--namespace", namespace])
    command.extend(["get", resource])
    if name:
        command.append(name)
    command.extend(["-o", "json"])
    location = f"{resource}/{name}" if name else resource
    if namespace:
        location += f" in namespace {namespace}"
    try:
        result = subprocess.run(command, capture_output=True, timeout=25, check=False)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise CheckFailed(f"cannot query {location} using kubectl ({type(error).__name__})") from None
    if result.returncode != 0:
        raise CheckFailed(f"cannot read {location} (kubectl exit {result.returncode}); check context, RBAC and resource existence")
    try:
        obj = json.loads(result.stdout)
    except (ValueError, UnicodeError):
        raise CheckFailed(f"Kubernetes returned invalid JSON for {location}") from None
    if not isinstance(obj, dict):
        raise CheckFailed(f"unexpected Kubernetes response for {location}")
    return obj


def collector_contract(args, daemonset):
    ref = f"{args.collector_namespace}/{args.collector_daemonset}"
    if (metadata(daemonset).get("deletionTimestamp") or
            daemonset.get("status", {}).get("observedGeneration", 0) < metadata(daemonset).get("generation", 1)):
        raise CheckFailed(f"collector DaemonSet {ref} is deleting or reconciling a new template")
    suffix = hashlib.sha256(ref.encode()).hexdigest()[:12]
    cache = None
    guard_tools = runpy.run_path(str(Path(__file__).with_name("render-collector-storage-guard.py")))
    for guard_kind in ("daemonsets", "pods"):
        name = f"memory-logs-cache-{suffix}-{guard_kind}"
        policy = get(args, "validatingadmissionpolicies.admissionregistration.k8s.io", name)
        binding = get(args, "validatingadmissionpolicybindings.admissionregistration.k8s.io", name)
        annotations = metadata(policy).get("annotations") or {}
        current_cache = annotations.get(CACHE, "")
        policy_spec = policy.get("spec", {})
        binding_spec = binding.get("spec", {})
        type_check = policy.get("status", {}).get("typeChecking") or {}
        if (metadata(policy).get("deletionTimestamp") or metadata(binding).get("deletionTimestamp") or
                annotations.get(GUARD_CONTRACT) != "v1" or
                annotations.get(GUARD_CONTAINER) != args.collector_container or
                policy_spec.get("failurePolicy") != "Fail" or policy_spec.get("paramKind") is not None or
                not policy_spec.get("matchConstraints") or not policy_spec.get("matchConditions") or
                not policy_spec.get("validations") or type_check.get("expressionWarnings") or
                binding_spec.get("policyName") != name or "Deny" not in binding_spec.get("validationActions", []) or
                binding_spec.get("matchResources") is not None or binding_spec.get("paramRef") is not None or
                (cache is not None and cache != current_cache)):
            raise CheckFailed(f"collector storage guard {name} does not enforce the expected contract")
        cache = current_cache
    try:
        guard_tools["render"](daemonset, args.collector_container, cache)
    except (AttributeError, KeyError, TypeError, ValueError):
        raise CheckFailed(f"collector DaemonSet {ref} does not match the guarded cache and host-root mounts") from None
    return cache, guard_tools["storage_contract"]


def collector_nodes(args, daemonset, cache, contract):
    uid = metadata(daemonset).get("uid")
    checked = set()
    pods = get(args, "pods", namespace=args.collector_namespace).get("items", [])
    for pod in pods:
        if not live_pod(pod) or not controller_owner(pod, "DaemonSet", uid, args.collector_daemonset):
            continue
        if not any(c.get("name") == args.collector_container and c.get("ready") is True
                   for c in pod.get("status", {}).get("containerStatuses", [])):
            continue
        spec = pod.get("spec", {})
        try:
            contract(spec, args.collector_container, cache)
        except (AttributeError, KeyError, TypeError, ValueError):
            continue
        node = spec.get("nodeName")
        if node:
            checked.add(node)
    return checked


def check_nodes(args, nodes, cache, collector_ready):
    in_region = [node for node in nodes if metadata(node).get("labels", {}).get(REGION) == args.region]
    if not in_region:
        raise CheckFailed(f"context contains no nodes labeled for region {args.region}")
    verified = {}
    failures = []
    shared = 0
    for node in in_region:
        meta = metadata(node)
        labels = meta.get("labels") or {}
        if labels.get(POOL) != "dedicated":
            shared += labels.get(POOL) == "shared"
            continue
        name = meta.get("name", "<unknown>")
        spec = node.get("spec", {})
        annotations = meta.get("annotations") or {}
        info = node.get("status", {}).get("nodeInfo", {})
        boot = info.get("bootID")
        reasons = []
        if labels.get("kubernetes.io/os") != "linux" or info.get("operatingSystem") != "linux":
            reasons.append("not a Linux node")
        if labels.get(VERIFIED) != "true" or not boot or annotations.get(BOOT) != boot:
            reasons.append("missing or stale current-boot storage proof")
        if args.require_auto_attestation and annotations.get(AUTO_OWNER) != "v1":
            reasons.append("storage proof is not managed by the automatic attestor")
        if annotations.get(CACHE) != cache:
            reasons.append("attestation has a different collector cache path")
        if not any(t.get("key") == TAINT and t.get("value") == "required" and t.get("effect") == "NoSchedule"
                   for t in spec.get("taints", [])):
            reasons.append("missing dedicated NoSchedule taint")
        if meta.get("deletionTimestamp") or spec.get("unschedulable") or not ready(node):
            reasons.append("node is deleting, cordoned, or not Ready")
        if name not in collector_ready:
            reasons.append("no Ready LoongCollector Pod with the attested mounts")
        if reasons:
            failures.append(f"{name}: {', '.join(reasons)}")
        else:
            verified[name] = annotations.get(DS_FILES) == boot
            print(f"PASS node {name}: current-boot proof and Ready LoongCollector")
    if shared:
        print(f"INFO {shared} shared node(s) excluded from dedicated production placement")
    if len(verified) < 2:
        failures.append(f"need at least 2 eligible dedicated nodes in {args.region}, found {len(verified)}; see node/README.md")
    if failures:
        raise CheckFailed("\nFAIL ".join(failures))
    return verified


def check_policy(args, eligible):
    policy = get(args, POLICY_RESOURCE, args.policy, args.namespace)
    meta = metadata(policy)
    annotations = meta.get("annotations") or {}
    if meta.get("deletionTimestamp") or SHARED in annotations:
        raise CheckFailed("production policy cannot be deleting or pinned to a single sharedNode")
    spec = policy.get("spec", {})
    target = spec.get("targetRef", {})
    name = target.get("name")
    if target.get("kind") != "Deployment" or not isinstance(name, str) or not re.fullmatch(r"[a-z0-9][a-z0-9.-]*", name):
        raise CheckFailed("policy must target a Deployment in its own namespace")
    needs_files = spec.get("mode", "DaemonSet") == "DaemonSet" and bool(spec.get("files"))
    status = policy.get("status", {})
    generation = meta.get("generation", 1)
    conditions = {c.get("type"): c for c in status.get("conditions", [])}
    for kind in ("StorageReady", "PipelinesReady", "TemplateApplied", "Ready"):
        condition = conditions.get(kind, {})
        if condition.get("status") != "True" or condition.get("observedGeneration") != generation:
            reason = condition.get("reason", "")
            reason = reason if re.fullmatch(r"[A-Za-z0-9_]{1,100}", reason) else "NoCurrentCondition"
            raise CheckFailed(f"LogPolicy {args.namespace}/{args.policy} {kind} is pending ({reason}); inspect its conditions")
    deployment = get(args, "deployments.apps", name, args.namespace)
    dep_meta = metadata(deployment)
    template = deployment.get("spec", {}).get("template", {})
    tmpl_meta = metadata(template)
    tmpl_spec = template.get("spec", {})
    selectors = tmpl_spec.get("nodeSelector") or {}
    if dep_meta.get("uid") != status.get("workloadUID") or not dep_meta.get("uid") or (
            tmpl_meta.get("annotations", {}).get(POLICY_UID) != meta.get("uid") or not meta.get("uid") or
            selectors.get(POOL) != "dedicated" or tmpl_spec.get("nodeName")):
        raise CheckFailed(f"Deployment {name} does not have the policy's dedicated placement and ownership")
    dep_status = deployment.get("status", {})
    count = deployment.get("spec", {}).get("replicas", 1)
    if count < 2 or dep_status.get("observedGeneration", 0) < dep_meta.get("generation", 1) or any(
            dep_status.get(key) != count for key in ("replicas", "updatedReplicas", "readyReplicas", "availableReplicas")):
        raise CheckFailed(f"Deployment {name} needs at least 2 Ready replicas and a completed rollout")
    revision = (dep_meta.get("annotations") or {}).get(REVISION)
    label = (tmpl_meta.get("labels") or {}).get(POLICY_LABEL)
    if not revision or not label:
        raise CheckFailed(f"Deployment {name} lacks its current revision or LogPolicy Pod label")
    owned_sets = {metadata(rs).get("uid") for rs in get(args, "replicasets.apps", namespace=args.namespace).get("items", [])
                  if not metadata(rs).get("deletionTimestamp") and
                  (metadata(rs).get("annotations") or {}).get(REVISION) == revision and
                  controller_owner(rs, "Deployment", dep_meta["uid"], name)}
    pod_nodes = []
    for pod in get(args, "pods", namespace=args.namespace).get("items", []):
        if (not live_pod(pod) or (metadata(pod).get("labels") or {}).get(POLICY_LABEL) != label or
                not any(controller_owner(pod, "ReplicaSet", uid) for uid in owned_sets)):
            continue
        node = pod.get("spec", {}).get("nodeName")
        if node not in eligible:
            raise CheckFailed(f"Deployment {name} has a current Ready Pod outside the eligible production nodes")
        if needs_files and not eligible[node]:
            raise CheckFailed(f"node {node} lacks a current-boot DaemonSet file volume proof")
        pod_nodes.append(node)
    if len(pod_nodes) != count or len(set(pod_nodes)) < 2:
        raise CheckFailed(f"Deployment {name} needs its {count} current Ready Pods on at least 2 eligible nodes; "
                          f"found {len(pod_nodes)} Pod(s) across {len(set(pod_nodes))} node(s)")
    print(f"PASS policy {args.namespace}/{args.policy}: {count} Ready replicas on {len(set(pod_nodes))} dedicated nodes")


def main():
    args = parse_args()
    try:
        nodes = get(args, "nodes").get("items", [])
        daemonset = get(args, "daemonsets.apps", args.collector_daemonset, args.collector_namespace)
        cache, contract = collector_contract(args, daemonset)
        daemonset_nodes = collector_nodes(args, daemonset, cache, contract)
        eligible = check_nodes(args, nodes, cache, daemonset_nodes)
        if args.policy:
            check_policy(args, eligible)
    except CheckFailed as error:
        print(f"FAIL {error}", file=sys.stderr)
        return 1
    print("PASS Kubernetes placement preflight. Host mounts, SLS delivery and cloud STS/no-IMDS acceptance require separate verification.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
