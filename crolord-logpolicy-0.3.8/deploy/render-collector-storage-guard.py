#!/usr/bin/env python3
"""Render admission rules for the cache and host-root mounts of a live DaemonSet."""

import argparse
import hashlib
import json
import posixpath
import re
import sys


API_VERSION = "admissionregistration.k8s.io/v1"
BUFFER_ENV = "LOONG_BUFFER_FILE_PATH"
HOST_ROOT = "/logtail_host"
RELATIVE_PATH_PART = r"(^|/)\.{1,2}(/|$)"
HOST_LOG_DIRECTORIES = (HOST_ROOT + "/var/log/pods", HOST_ROOT + "/var/lib/kubelet/pods")


def literal(value):
    return json.dumps(value)


def canonical_path(value, field):
    if not isinstance(value, str) or not re.fullmatch(r"/(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_.-]+", value):
        raise ValueError(f"{field} must be a literal absolute directory")
    if posixpath.normpath(value) != value:
        raise ValueError(f"{field} must be canonical")
    return value


def contains_path(parent, child):
    return child.rstrip("/") == parent.rstrip("/") or child.startswith(parent.rstrip("/") + "/")


def unambiguous_mount_path(path):
    return path.startswith("/") and "//" not in path and not {".", ".."}.intersection(path.split("/"))


def select_one(values, predicate, label):
    found = [value for value in values if predicate(value)]
    if len(found) != 1:
        raise ValueError(f"expected exactly one {label}")
    return found[0]


def storage_contract(pod, container_name, expected_host_path):
    container = select_one(pod["containers"], lambda item: item["name"] == container_name, "collector container")
    env = select_one(container.get("env", []), lambda item: item["name"] == BUFFER_ENV, BUFFER_ENV)
    if "valueFrom" in env:
        raise ValueError(f"{BUFFER_ENV} must use a literal value")
    cache = canonical_path(env.get("value"), BUFFER_ENV)
    mounts = container.get("volumeMounts", [])
    if not all(unambiguous_mount_path(item["mountPath"]) for item in mounts):
        raise ValueError("collector mount paths must be absolute and cannot use ambiguous path components")
    root = select_one(mounts, lambda item: item["mountPath"] == HOST_ROOT, HOST_ROOT + " mount")
    cache_mount = max(
        (item for item in mounts if contains_path(item["mountPath"], cache)),
        key=lambda item: len(item["mountPath"]),
        default=None,
    )
    if cache_mount is None:
        raise ValueError("the collector must mount a dedicated writable hostPath for its cache")
    cache_mount_path = canonical_path(cache_mount["mountPath"], "cache mountPath")
    volumes = {volume["name"]: volume.get("hostPath", {}).get("path") for volume in pod.get("volumes", [])}
    for mount in (root, cache_mount):
        if mount.get("subPath") or mount.get("subPathExpr"):
            raise ValueError("the collector cache and host-root mounts cannot use subPath")
    if volumes.get(root["name"]) != "/" or not root.get("readOnly") or root.get("mountPropagation") != "HostToContainer":
        raise ValueError("the collector must mount /logtail_host read-only from / with HostToContainer propagation")
    host_volume = canonical_path(volumes.get(cache_mount["name"]), "cache hostPath")
    suffix = cache.removeprefix(cache_mount_path).lstrip("/")
    if cache_mount.get("readOnly") or posixpath.join(host_volume, suffix).rstrip("/") != expected_host_path:
        raise ValueError("the collector's writable hostPath does not map to the supplied attested node cache path")
    if any(item is not cache_mount and contains_path(cache_mount_path, item["mountPath"]) for item in mounts):
        raise ValueError("a nested collector mount overrides part of the cache mount")
    for directory in HOST_LOG_DIRECTORIES:
        if any(
            item is not root and (contains_path(item["mountPath"], directory) or contains_path(directory, item["mountPath"]))
            for item in mounts
        ):
            raise ValueError(f"another collector mount overrides {directory}")
    return cache, cache_mount, host_volume, root


def valid_mount(mount, read_only, propagation=None):
    parts = [
        f"m.name == {literal(mount['name'])}",
        f"m.mountPath == {literal(mount['mountPath'])}",
        "(!has(m.subPath) || m.subPath == '')",
        "(!has(m.subPathExpr) || m.subPathExpr == '')",
    ]
    parts.append("has(m.readOnly) && m.readOnly" if read_only else "(!has(m.readOnly) || !m.readOnly)")
    if propagation is not None:
        parts.append(f"has(m.mountPropagation) && m.mountPropagation == {literal(propagation)}")
    return " && ".join(parts)


def path_overlap(path):
    return (
        f"m.mountPath == '/' || m.mountPath == {literal(path)} || "
        f"m.mountPath.startsWith({literal(path + '/')}) || {literal(path)}.startsWith(m.mountPath + '/') || "
        f"(m.mountPath.endsWith('/') && {literal(path)}.startsWith(m.mountPath))"
    )


def admission_objects(key, resource, group, match, pod_spec, contract, container_name, expected_host_path):
    cache, cache_mount, host_volume, root = contract
    name = f"memory-logs-cache-{key}-{resource}"
    pod = "variables.pod"
    container = "variables.collector[0]"
    hosts = [(cache_mount["name"], host_volume), (root["name"], "/")]
    checks = [
        "size(variables.collector) == 1",
        f"has({container}.env) && {container}.env.filter(e, e.name == {literal(BUFFER_ENV)}).size() == 1 && "
        f"{container}.env.exists(e, e.name == {literal(BUFFER_ENV)} && !has(e.valueFrom) && has(e.value) && e.value == {literal(cache)})",
        f"has({container}.volumeMounts) && {container}.volumeMounts.exists(m, {valid_mount(cache_mount, False)})",
        f"{container}.volumeMounts.exists(m, {valid_mount(root, True, 'HostToContainer')})",
        f"{container}.volumeMounts.all(m, m.mountPath.startsWith('/') && !m.mountPath.contains('//') && "
        f"!m.mountPath.matches({literal(RELATIVE_PATH_PART)}))",
        f"!{container}.volumeMounts.exists(m, m.mountPath.startsWith({literal(cache_mount['mountPath'] + '/')}))",
    ]
    for directory in HOST_LOG_DIRECTORIES:
        checks.append(f"!{container}.volumeMounts.exists(m, m.mountPath != {literal(HOST_ROOT)} && ({path_overlap(directory)}))")
    for volume, source in hosts:
        checks.append(f"has({pod}.volumes) && {pod}.volumes.exists(v, v.name == {literal(volume)} && has(v.hostPath) && v.hostPath.path == {literal(source)})")

    policy = {
        "apiVersion": API_VERSION,
        "kind": "ValidatingAdmissionPolicy",
        "metadata": {
            "name": name,
            "annotations": {
                "memorylogs.example.com/cache-path": expected_host_path,
                "memorylogs.example.com/collector-container": container_name,
                "memorylogs.example.com/guard-contract": "v1",
            },
        },
        "spec": {
            "failurePolicy": "Fail",
            "matchConstraints": {"resourceRules": [{
                "apiGroups": [group],
                "apiVersions": ["v1"],
                "operations": ["CREATE", "UPDATE"],
                "resources": [resource],
            }]},
            "matchConditions": [{"name": "collector", "expression": match}],
            "variables": [
                {"name": "pod", "expression": pod_spec},
                {"name": "collector", "expression": f"{pod}.containers.filter(c, c.name == {literal(container_name)})"},
            ],
            "validations": [{
                "expression": " && ".join(f"({check})" for check in checks),
                "message": "LoongCollector storage must retain its approved cache hostPath and read-only host-root mounts",
            }],
        },
    }
    binding = {
        "apiVersion": API_VERSION,
        "kind": "ValidatingAdmissionPolicyBinding",
        "metadata": {"name": name},
        "spec": {"policyName": name, "validationActions": ["Deny"]},
    }
    return [policy, binding]


def render(daemonset, container_name, expected_host_path):
    if daemonset.get("apiVersion") != "apps/v1" or daemonset.get("kind") != "DaemonSet":
        raise ValueError("pass the live LoongCollector apps/v1 DaemonSet JSON on stdin")
    metadata = daemonset["metadata"]
    namespace, name = metadata["namespace"], metadata["name"]
    host_path = canonical_path(expected_host_path, "attested host cache path")
    if not host_path.startswith(("/var/lib/", "/var/log/")):
        raise ValueError("the attested host cache path must be below /var/lib or /var/log")
    storage = storage_contract(daemonset["spec"]["template"]["spec"], container_name, host_path)
    key = hashlib.sha256((namespace + "/" + name).encode()).hexdigest()[:12]
    namespace_match = f"request.namespace == {literal(namespace)}"
    daemonset_match = f"{namespace_match} && object.metadata.name == {literal(name)}"
    owner = (
        "metadata.ownerReferences.exists(r, r.kind == 'DaemonSet' && r.apiVersion == 'apps/v1' "
        f"&& r.name == {literal(name)} && has(r.controller) && r.controller)"
    )
    pod_match = (
        f"{namespace_match} && ((has(object.metadata.ownerReferences) && object.{owner}) || "
        f"(oldObject != null && has(oldObject.metadata.ownerReferences) && oldObject.{owner}))"
    )
    items = admission_objects(key, "daemonsets", "apps", daemonset_match, "object.spec.template.spec", storage, container_name, host_path)
    items += admission_objects(key, "pods", "", pod_match, "object.spec", storage, container_name, host_path)
    return {"apiVersion": "v1", "kind": "List", "items": items}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--container", required=True)
    parser.add_argument("--host-cache-path", required=True)
    args = parser.parse_args()
    try:
        guard = render(json.load(sys.stdin), args.container, args.host_cache_path)
    except (AttributeError, KeyError, TypeError, ValueError) as error:
        parser.exit(1, f"Collector storage guard: {error}\n")
    json.dump(guard, sys.stdout, indent=2)
    print()


if __name__ == "__main__":
    main()
