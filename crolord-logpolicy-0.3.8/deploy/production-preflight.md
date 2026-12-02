# ACK 生产部署只读预检

准备专用节点后，在已授权的管理终端运行。命令需要 `python3`、`kubectl` 和准确的硅谷 ACK context。先用 `kubectl config get-contexts` 确认 context，再显式传入。脚本只读取 Kubernetes 资源，不打印原始资源、令牌或条件的消息正文。使用自定义 LoongCollector 名称时可传入 `--collector-namespace`、`--collector-daemonset`、`--collector-container`。

```bash
cd /crolord-logpolicy-0.3.8
export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"
ACK_CONTEXT=$(kubectl config current-context)
python3 deploy/production-preflight.py --kubeconfig "$KUBECONFIG" --context "$ACK_CONTEXT"
```

脚本核对至少两台可调度的专用 Linux 工作节点、与当前 boot ID 和缓存宿主路径一致的存储证明、采集器准入保护，以及每台节点实际 Ready 的 LoongCollector Pod。共享单节点 `sharedNode` 用于受控验证，不计入生产多节点放行。任一专用节点证明过期时按 [节点准备](../node/README.md) 在对应宿主机重新核验后再放行。

生产要求使用自动登记时加 `--require-auto-attestation`，可确认选定专用节点的当前证明已被 0.3.6 自动管理。旧版证明需要显式开启接管并通过新核验。

应用已经部署时，增加命名空间和现有 LogPolicy 名称。

```bash
python3 deploy/production-preflight.py --kubeconfig "$KUBECONFIG" --context "$ACK_CONTEXT" \
  --namespace my-app --policy nginx-logs
```

核对当前代的策略条件、目标 Deployment UID 与模板标记，要求滚动更新完成且至少两个 Ready 副本分布在不同的专用节点上。使用 DaemonSet 采集应用文件时，同时核对副本所在节点的当前启动文件卷证明。这个检查验证当前分布，生产配置还应配置拓扑分布或反亲和性，并单独验证节点离线或正常排空时的调度和容量。

节点标签和注解代表受信运维记录的证明，宿主机 `tmpfs` 和 swap 仍按节点文档验收。实际 SLS 收数、身份来源、STS 换发、不依赖 IMDS 和凭证过期恢复需要在真实云环境分别验证。用实际运行的采集器，在阻断非预期凭证来源的隔离环境测试收数，至少覆盖一次令牌过期或换发窗口，并在服务支持的审计记录中确认实际调用身份。`Ready` 和本脚本不会证明凭证来源或数据已送达。
