# 存量 ACK Worker 挂载切换

已通过当次启动验证的节点直接进入平台安装流程。以下步骤面向仍以磁盘存储 CRI 日志和采集缓存的共享节点。准备维护窗口，先确认存量节点有足够容量接管业务、PodDisruptionBudget 可满足、系统组件能在其他节点提供服务。逐台完成并恢复 Ready 和 SLS 收数后，再处理下一台。节点切换包含一次正常重启。

## 适配范围和预检

包内 `node/existing-node-tmpfs.sh` 针对已验收的 ACK Linux 主机布局。系统使用 systemd 管理 containerd 和 kubelet，原 `/etc/fstab` 将 `/var/lib/container/log` 绑定至 `/var/log/pods`，LoongCollector 缓存为 `/var/lib/kube-system-logtail-ds/checkpoint` 且底层为 ext4。脚本通过实际介质、目录实体和 Boot ID 校验布局。其他布局需要平台适配挂载与启动依赖后重新验收。切换方案的测试限额为 CRI 256 MiB、采集缓冲 512 MiB，每处 65,536 个 inode。容量按节点上的所有 CRI 容器日志和业务峰值核算。已有磁盘日志留在原目录，内存模板用于切换后生成的记录。

在管理终端确认目标节点和采集器布局。

```bash
SOURCE=crolord-logpolicy-0.3.8
NODE='worker-a'
BOOT=$(kubectl --context "$ACK_CONTEXT" get node "$NODE" -o jsonpath='{.status.nodeInfo.bootID}')
test -n "$BOOT"
bash deploy.sh guard > collector-storage-guard.json
kubectl --context "$ACK_CONTEXT" get pdb -A
kubectl --context "$ACK_CONTEXT" get pods -A --field-selector "spec.nodeName=$NODE" -o wide
```

先从现有独立运维终端确认能访问 ACK API 和 ECS 救援控制台。将源码包中的节点脚本传到目标 ECS，用上面得到的目标 Boot ID 进行主机检查。

```bash
# 在目标宿主机执行，BOOT 为管理终端刚读取的该节点 Boot ID
sudo bash crolord-logpolicy-0.3.8/node/existing-node-tmpfs.sh check "$BOOT"
```

## 在维护窗口切换

从独立终端根据业务维护流程排空目标节点，遵守 PDB 并检查受保护的本地数据。命令失败则先处理具体阻塞项，确认替代副本和访问链路后再继续。

```bash
kubectl --context "$ACK_CONTEXT" cordon "$NODE"
kubectl --context "$ACK_CONTEXT" drain "$NODE" --ignore-daemonsets --timeout=10m
```

在同一台目标宿主机进行配置暂存。脚本核对 Boot ID，备份原 fstab 并配置下次启动的持久挂载和 systemd 依赖。确认前述步骤通过且当前维护窗口允许，再单独执行正常重启。

```bash
sudo bash crolord-logpolicy-0.3.8/node/existing-node-tmpfs.sh stage "$BOOT"
sudo systemctl reboot
```

## 核验当次启动并恢复调度

重连目标宿主机。收集系统启动验证器的输出，通过已有可信运维通道传回管理终端。

```bash
sudo /usr/local/libexec/crolord-existing-node-tmpfs-verify --json > node-proof.json
systemctl is-active kubelet containerd
findmnt -T /var/log/pods
findmnt -T /var/lib/kube-system-logtail-ds/checkpoint
swapon --show
```

管理终端收到本次启动证明后执行，保留原节点调度和标签约束。共享登记使用 Kubernetes Node 名称对应的节点身份、受保护 label、启动 ID 及实际缓存路径。

```bash
CURRENT_BOOT=$(jq -er '.bootID' node-proof.json)
test "$CURRENT_BOOT" != "$BOOT"
kubectl --context "$ACK_CONTEXT" wait --for="jsonpath={.status.nodeInfo.bootID}=$CURRENT_BOOT" \
  "node/$NODE" --timeout=3m
kubectl --context "$ACK_CONTEXT" wait --for=condition=Ready "node/$NODE" --timeout=3m
bash "$SOURCE/node/attest-node.sh" "$ACK_CONTEXT" "$NODE" --shared < node-proof.json
kubectl --context "$ACK_CONTEXT" -n kube-system get pods --field-selector "spec.nodeName=$NODE" -o wide
kubectl --context "$ACK_CONTEXT" uncordon "$NODE"
```

恢复可调度后检查该节点实际采集 Pod 已 Ready，使用业务新标记确认 SLS 到达。完成两台后运行 `bash deploy.sh check "$NODE_A" "$NODE_B"` 和包内端到端验收。

## 回退宿主机

若节点切换未通过，保持排空状态。已纳管业务先走 [应用回退](README.md#6-回退)，否则新实例可能继续被策略调度到待回退节点。已有节点证据时先撤销本次登记。共享 LogPolicy 要等它列出的所有节点证明就绪，回退节点前评估同组应用下次 rollout 的影响。

```bash
kubectl --context "$ACK_CONTEXT" label node "$NODE" memorylogs.example.com/pool- \
  sls-logs.node-restriction.kubernetes.io/verified- \
  sls-logs.node-restriction.kubernetes.io/shared-node-
kubectl --context "$ACK_CONTEXT" annotate node "$NODE" memorylogs.example.com/boot-id- \
  memorylogs.example.com/cache-path- logging.crolord.roliyal.com/ds-files-boot-id-
```

在该节点执行回退，此步骤再次需要维护重启。脚本会核对备份及当前 fstab，异常时从控制台核对后再恢复。

```bash
sudo bash crolord-logpolicy-0.3.8/node/existing-node-tmpfs.sh rollback
sudo systemctl reboot
```

复核原挂载、节点 Ready、LoongCollector Ready 和真实 SLS 收数后放行调度。挂载改变后按本手册重新核验节点。最初的单节点运维记录见 [历史挂载说明](crolord-logpolicy-0.3.8/node/EXISTING-NODE.md)。
