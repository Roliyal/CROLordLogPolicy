# Attach CROLord LogPolicy

Install the platform chart and configure the verified logging nodes once. Attach an existing Deployment by setting its name. Helm uses the release namespace to find the Deployment and the release name as the LogPolicy name.

```sh
helm upgrade --install nginx-logs ./charts/attach -n my-app --set workload=nginx
kubectl -n my-app wait --for=condition=Ready logpolicy/nginx-logs --timeout=10m
```

## Existing shared node

For a new single-workload policy, set `sharedNode` to the exact Kubernetes Node name after the platform operator verifies and attests that node in shared mode. LogPolicy pins the workload to that verified node. Existing nodes remain available to other workloads without the dedicated `NoSchedule` taint.

```sh
helm upgrade --install nginx-logs ./charts/attach -n my-app --set workload=nginx \
  --set-string sharedNode=worker-a
```

The application chart expresses single-node placement through a LogPolicy annotation. Prepare the host storage and protected node attestation first using the existing-node maintenance procedure. Keep `sharedNode` in your release values for subsequent upgrades.

## Existing shared nodes

Set `sharedNodes` for a new LogPolicy that can use two or more storage-attested shared nodes. Apply the 0.3.8 CRD and upgrade the platform controller before using this option.

```yaml
workload: nginx
sharedNodes:
  - worker-a
  - worker-b
```

```sh
helm upgrade --install nginx-logs ./charts/attach -n my-app -f nginx-logs.yaml
kubectl -n my-app wait --for=condition=Ready logpolicy/nginx-logs --timeout=10m
```

Use unique Kubernetes node names and leave `sharedNode` empty. The controller verifies storage for all listed nodes and preserves the Deployment's scheduling constraints. Configure replica count and pod spreading on the Deployment if it needs to run replicas across the listed nodes. The node list is part of the immutable `LogPolicy.spec`.

## Multiple Deployments

Use a `workloads` list to attach multiple existing Deployments in the same namespace to native stdout/stderr collection. Omit the singular `workload` field. Each target has a separate LogPolicy with a stable name that Helm prints. Reuse the same release to add workloads and include the whole desired list in each upgrade.

```yaml
workloads: [nginx, orders, payment]
```

Add `sharedNodes` to these values to give every new policy in the release the same allowed nodes.

```sh
helm upgrade --install app-logs ./charts/attach -n my-app -f app-logs.yaml
kubectl -n my-app get logpolicy -l app.kubernetes.io/instance=app-logs
```

**Removing a workload from the list leaves its LogPolicy and logging active.** Use the platform rollback procedure to detach it. Keep the same release and input style when upgrading a live policy. For workloads in another namespace, create another release in that namespace.

## Application files

The LogPolicy uses the platform SLS destination and DaemonSet mode by default. It collects stdout and stderr through the CRI log path. To collect a separate application file, use a single-workload release and choose its container and directory explicitly. Files from the listed directory are stored in a memory volume shared with the collector. The default match is `*.log` and the default volume limit is `32Mi` for each directory.

```yaml
workload: nginx
mode: Sidecar
files:
  - container: nginx
    directory: /var/log/nginx-app
```

Use the same Helm command with `-f nginx-logs.yaml` instead of `--set workload=nginx` when installing the file-collection policy. `mode: Sidecar` collects shared files by Sidecar and stdout/stderr by the existing DaemonSet. For DaemonSet file collection, keep the default mode and use nodes that have passed the file volume preflight.

`LogPolicy.spec` is immutable after creation. To change the target or routing, use the platform rollback and migration procedure. Helm uninstall preserves this LogPolicy and leaves the installed logging configuration active.
