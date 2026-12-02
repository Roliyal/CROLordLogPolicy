# 在现有硅谷 ACK 工作节点切换到 tmpfs

本流程针对 `worker-a` 的两处既有配置。原生容器日志由 `/etc/fstab` 将 `/var/lib/container/log` 绑定到 `/var/log/pods`。LoongCollector 缓存在根盘的 `/var/lib/kube-system-logtail-ds/checkpoint`。脚本校验这两个路径，保留 NVMe 上的原日志与根盘缓存，并只替换指定日志挂载的启动配置。

这条流程使用一次正常 ECS 重启。唯一节点上的应用和组件会暂时不可用。请准备 ECS 控制台远程连接，以便 SSH 或 Kubernetes 不可用时恢复旧挂载。共享模式校验节点名、当前 boot ID、保护标签与挂载证明，无需给唯一的工作节点加专用污点。其他工作负载仍可调度在该节点，它们的原生容器日志也会使用同一个有上限的 CRI tmpfs。测试容量分别为 CRI `256MiB`、缓存 `512MiB`，每处 `65536` 个 inode。

## 升级现有 Helm Release

在这台 ECS 的管理终端执行。两个 Chart 读取本地包，镜像推送到原有 ACR。

```bash
cd /crolord-logpolicy-0.3.7
export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"
NODE=worker-a

(
  set -euo pipefail
  IMAGE=$(bash deploy/push-image.sh example-registry-vpc.us-west-1.cr.aliyuncs.com/sls/controller)
  helm upgrade crolord-logpolicy ./helm/crolord-logpolicy-0.3.7.tgz \
    -n crolord-logpolicy-system --reuse-values --set-string controllerImage="$IMAGE" \
    --wait --timeout 5m
  helm upgrade logdemo-logs ./helm/crolord-logpolicy-attach-0.3.7.tgz \
    -n ack-sls-online-demo --reuse-values --set-string sharedNode="$NODE"
)
```

## 检查并准备挂载

```bash
(
  set -euo pipefail
  BOOT=$(kubectl get node worker-a -o jsonpath='{.status.nodeInfo.bootID}')
  sudo bash node/existing-node-tmpfs.sh check "$BOOT"
  kubectl -n kube-system get ds loongcollector-ds -o json |
    python3 deploy/render-collector-storage-guard.py --container loongcollector \
      --host-cache-path /var/lib/kube-system-logtail-ds/checkpoint >/dev/null
  kubectl -n ack-sls-online-demo get deployment logdemo \
    -o jsonpath='{.metadata.annotations.deployment\.kubernetes\.io/revision}{"\n"}' \
    > logdemo-before-shared.revision
  [[ $(< logdemo-before-shared.revision) =~ ^[1-9][0-9]*$ ]]
  sudo bash node/existing-node-tmpfs.sh stage "$BOOT"
)
```

`check` 是只读检查。`stage` 备份并写入下次开机的挂载配置，不重启节点或热切换挂载。备份在 `/var/lib/crolord-existing-node-tmpfs`，旧标准输出日志仍在 `/var/lib/container/log`。两处 `tmpfs` 使用 `nofail` 以保留系统登录路径，kubelet 与 containerd 启动时仍强制依赖两处 `tmpfs` 和校验脚本。

只有准备成功，并且维护窗口允许中断时，才单独执行正常重启。

```bash
sudo systemctl reboot
```

## 重启后核验并激活

重新登录同一 ECS，运行下面的命令。需要 `kubectl`、`jq` 和 `sha256sum`。

```bash
cd /crolord-logpolicy-0.3.7
export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"

(
  set -euo pipefail
  NODE=worker-a
  BOOT=$(cat /proc/sys/kernel/random/boot_id)
  sudo /usr/local/libexec/crolord-existing-node-tmpfs-verify --json > node-proof.json
  systemctl is-active --quiet kubelet
  systemctl is-active --quiet containerd
  kubectl wait --for="jsonpath={.status.nodeInfo.bootID}=$BOOT" "node/$NODE" --timeout=3m
  kubectl wait --for=condition=Ready "node/$NODE" --timeout=3m
  bash node/attest-node.sh "$(kubectl config current-context)" "$NODE" --shared < node-proof.json
  kubectl -n ack-sls-online-demo wait --for=condition=Ready logpolicy/logdemo-logs --timeout=8m
)
```

验收时向原 `logdemo` Service 的 `/emit` 发一条新标记，在 ACK / `kubectl logs` 找到 stdout 与 stderr，再在 `example-project/example-logstore` 找到三条标记。重启前 NVMe 上的旧日志仍在原目录，ACK 原生日志页读取的是重启后当前的容器日志路径。

## 回退

如果挂载核验失败且策略尚未应用，通过 SSH 或 ECS 控制台在同一台机上恢复原持久配置。回退脚本会检查备份来自本机，并拒绝覆盖后来手工修改的 fstab。

```bash
cd /crolord-logpolicy-0.3.7
sudo bash node/existing-node-tmpfs.sh rollback
sudo systemctl reboot
```

如果策略已改动 Pod 模板，正常回退先停用 `logdemo-logs` 的协调，在 API 正常时恢复 `logdemo` 的原模板，再撤销本次节点证明和恢复宿主机挂载。以下命令针对本次唯一的共享策略。用源 Deployment 清单恢复模板也可。遇到 Kubernetes 暂时无法访问时，优先从 ECS 控制台恢复宿主机，并在 API 恢复后处理策略和应用模板。回退到原盘意味着退出本次内存日志测试。

```bash
(
  set -euo pipefail
  NODE=worker-a
  NS=ack-sls-online-demo
  REV=$(tr -d '[:space:]' < logdemo-before-shared.revision)
  [[ "$REV" =~ ^[1-9][0-9]*$ ]]
  kubectl -n "$NS" delete logpolicy logdemo-logs --ignore-not-found
  kubectl -n "$NS" rollout undo deployment/logdemo --to-revision="$REV"
  kubectl -n "$NS" rollout status deployment/logdemo --timeout=5m
  kubectl label node "$NODE" memorylogs.example.com/pool- \
    sls-logs.node-restriction.kubernetes.io/verified- \
    sls-logs.node-restriction.kubernetes.io/shared-node-
  kubectl annotate node "$NODE" memorylogs.example.com/boot-id- memorylogs.example.com/cache-path-
  sudo bash node/existing-node-tmpfs.sh rollback
)
```

在下一次维护重启后检查原日志目录显示 `ext4`。同一节点重新尝试切换前，先将 `/var/lib/crolord-existing-node-tmpfs` 移到单独的备份位置。
