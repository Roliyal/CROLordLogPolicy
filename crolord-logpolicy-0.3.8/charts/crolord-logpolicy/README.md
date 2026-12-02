# CROLord LogPolicy Controller

This chart installs a cluster-wide controller for the existing ACK LoongCollector and SLS setup in `us-west-1`. The application chart consumes the default SLS destination configured here. The controller checks verified node storage and the collector before rolling a workload. The chart does not change ACK nodes or install a second LoongCollector DaemonSet.

Use a current Helm 3 client, version 3.17 or newer when adopting an existing controller. Fill in `controllerImage`, `defaults.project` and `defaults.logstore` once per cluster. Use a registry that ACK can pull from and the digest built for the release. Where the ACK ACR credential helper restricts namespaces and ServiceAccounts, allow `crolord-logpolicy-system/crolord-logpolicy` before installing.

```yaml
controllerImage: "REPLACE_WITH_YOUR_CONTROLLER_IMAGE_AT_DIGEST"
defaults:
  project: example-project
  logstore: example-logstore
```

Install once per cluster from the release root. Helm reads the chart from the local directory.

```bash
helm upgrade --install crolord-logpolicy ./charts/crolord-logpolicy \
  --namespace crolord-logpolicy-system --create-namespace \
  --values platform-values.yaml --wait --timeout 5m
```

Set `sidecar.image` to a verified digest and `sidecar.accountId` to the quoted numeric account UID only when you want to offer Sidecar file collection. The account UID identifies the SLS account. The chart contains no long-term AccessKey values.

Leave `machineGroup` empty for automatic DaemonSet machine-group association. The controller uses the managed default name reported by the verified DaemonSet and its ready Pods. The ACK LoongCollector operator creates the named group in the destination Project if it is missing. If the collector does not provide a consistent managed name, ACK resolves the default and the controller verifies it from the operator's applied configuration. Verify the actual group, collector heartbeat and log delivery. [AliyunPipelineConfig machine groups](https://www.alibabacloud.com/help/zh/sls/kubernetes-cr-parameter-description)

Each policy retains the default destination it resolved on first reconciliation. Clearing a previous `machineGroup` Helm value when upgrading to 0.3.1 preserves existing policy bindings. To migrate an already attached workload to another destination or group, first plan a transition for its SLS pipelines.

## Upgrading the Controller

Version 0.3.4 elects one active replica through the `crolord-logpolicy` Lease in the release namespace. `replicaCount` defaults to 1. Use `replicaCount: 2` when the scheduler can place controllers on two distinct Linux hosts. Set `tolerateDedicatedLogNodes: true` to make the dedicated logging nodes eligible if they have spare capacity. Readiness checks API access, including for the standby. Check the current Lease holder for leadership and use an SLS query for delivery.

The controller Deployment uses `RollingUpdate` by default. A singleton permits one surge Pod. Multiple replicas permit one unavailable Pod and zero surge Pods, so required hostname anti-affinity can succeed with exactly as many eligible hosts as replicas. Multiple replicas also receive a PodDisruptionBudget for voluntary evictions. When upgrading directly from 0.3.3 or earlier without Lease support, set `updateStrategy: Recreate` for that upgrade so the older reconciler exits before the new one starts. Existing collectors continue to use their configured pipelines.

Version 0.3.8 adds the optional `LogPolicy.spec.sharedNodes` field. Apply and establish the bundled CRD before enabling multi-node policies. Helm upgrades skip existing CRDs in `crds/`.

```bash
kubectl apply -f charts/crolord-logpolicy/crds/logpolicies.yaml &&
  kubectl wait --for=condition=Established crd/logpolicies.logging.crolord.roliyal.com --timeout=2m &&
  helm upgrade crolord-logpolicy ./charts/crolord-logpolicy \
    -n crolord-logpolicy-system --reuse-values \
    --set-string controllerImage="$CONTROLLER_IMAGE" --wait --timeout 5m
```

Set `CONTROLLER_IMAGE` to the 0.3.8 controller image reference including its digest before running the upgrade.

After rollout, use `kubectl -n crolord-logpolicy-system get lease crolord-logpolicy` to check that the holder is a running Controller Pod. Check each policy's storage and pipeline conditions before testing log delivery. To roll back to a version without leader election, scale this controller to zero and wait for all its Pods to exit before running `helm rollback`.

## Upgrading a 0.2.0 manifest installation

Review the existing `crolord-logpolicy` Deployment and ServiceAccount under `crolord-logpolicy-system` and the ClusterRole and ClusterRoleBinding named `crolord-logpolicy`. For these same objects installed from the previous release, adopt them into this Helm release. Preserve the existing configuration in your platform values. Apply the shipped CRD first because Helm does not update existing CRDs installed from `crds/`.

```bash
kubectl apply -f charts/crolord-logpolicy/crds/logpolicies.yaml
kubectl wait --for=condition=Established crd/logpolicies.logging.crolord.roliyal.com --timeout=2m
helm upgrade --install crolord-logpolicy ./charts/crolord-logpolicy \
  --namespace crolord-logpolicy-system --values platform-values.yaml \
  --take-ownership --wait --timeout 5m
```

Review with `--dry-run=server` before the first adoption. During adoption, Helm adds release ownership to the named controller resources. Uninstalling afterward removes those controller resources. The CRD and workload policies retain their independent lifecycle. The old `0.1.x` resources have other names and remain independent; follow the workload migration runbook for them.
