# 在 ACK 验证 OOM 前的日志

这个验收从两个批次区分正常收数与故障前的收数。测试程序先写一组基线标记，再写一组临近故障的标记。第二组的三条日志分别写入 stdout、stderr 和应用 `tmpfs` 文件。随后程序触碰内存触发应用容器 **32 MiB cgroup OOM**。Helm 安装、业务接入和现有节点无需执行任何故障注入。

## 运行

使用已启用 CROLord LogPolicy、有已核验节点的 ACK 集群。提前创建空闲测试命名空间，例如 `crolord-oom-ack`，并通过现有 ACR 免密组件覆盖该命名空间的默认 ServiceAccount。该命名空间应允许所选官方采集模式，如 Sidecar 镜像准入和用户 ID 要求。

在 `crolord-logpolicy-0.3.8` 目录用 Go 1.26 或更高版本编译两个架构的测试程序，再用已登录 ACR 的 Docker 推送测试镜像。可在具有构建工具的终端完成这一步。

```bash
export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"
export ACK_CONTEXT="$(kubectl config current-context)"
mkdir -p tests/oom/dist/linux-{amd64,arm64}
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
    -o "tests/oom/dist/linux-$arch/oom-probe" ./tests/oom
done
(
  cd tests/oom
  sha256sum dist/linux-amd64/oom-probe dist/linux-arm64/oom-probe > dist/SHA256SUMS
)
repo='example-registry-vpc.us-west-1.cr.aliyuncs.com/sls/controller'
image="$(bash tests/oom/build-image.sh "$repo")"
test -n "$image" &&
  bash tests/oom/run.sh crolord-oom-ack "$image"
```

默认 SLS 目的地为硅谷 `example-project/example-logstore`，默认以 `Sidecar` 模式采文件。按需设置 `CROLORD_OOM_PROJECT` 和 `CROLORD_OOM_LOGSTORE`。在命令末尾传入 `DaemonSet` 可以验证纯 DaemonSet 模式的文件路径。选择该模式前先按节点文档完成 DaemonSet 对 Pod 内存卷的可见性检查。如需先在 SLS 核对基线，再触发故障，可设置 `CROLORD_OOM_CONFIRM_BASELINE=1`。

终端会显示 Pod UID、应用重启次数、`OOMKilled`、`kubectl logs --previous` 找到的两条标准流日志，以及仍在同一个 Pod 的 `tmpfs` 里的文件日志。Sidecar 模式还核对采集器在这次应用 OOM 期间未重启。在 ACK Pod 日志页可尝试查看该应用容器的上一实例，也可以直接用上面的终端证据。

最后到 SLS 的目标 Logstore 查最近 15 分钟，粘贴脚本给出的查询，并逐条核对三个故障标记。首次验证可检查 Logstore 是否启用全文索引。等待索引就绪后重查，或打开原始日志用 `*` 查看对应时间范围。查询使用现有控制台身份，无需将密钥输入脚本。**只有三个故障标记都出现在 SLS，才通过此次端到端 OOM 验收。** 统计时按标记去重，采集器重试可能重复投递。

## 验收范围

- 容器 OOM 前已经写到标准流和文件的日志有机会被仍在运行的采集器继续上报。仍留在应用进程缓冲区里的日志，SIGKILL 后无法补发。
- 失败后保留现场。脚本退出非零时会列出测试策略和 Pod 状态。一次通过说明这次演练的三条记录均收到，无法保证无限积压、反复崩溃及节点故障期间的全量日志。
- Pod 被驱逐后，Pod 的 `emptyDir` 会被删除。节点掉电后，本节点尚在内存的所有日志都可能丢失。已经由 SLS 接收的记录仍可查询。整 Pod 驱逐、节点宕机、SLS 不可达和 `tmpfs` 满属于另行验收的场景，这个命令只触发单个测试应用容器 OOM。

## 清理测试资源

把下面的 `NS` 和 `RUN` 替换成脚本最后显示的测试资源。先记下这次策略的 UID 和生成的规则，停止协调后再删除对应规则。该脚本生成一个应用 Deployment 和一个 LogPolicy，规则由控制器生成。SLS 已收到的测试记录遵循 Logstore 的保留期。

```bash
(
  set -euo pipefail
  NS=crolord-oom-ack
  RUN=crolord-oom-替换为本次编号
  [[ $NS =~ ^crolord-oom(-[a-z0-9-]+)?$ && $RUN =~ ^crolord-oom-[0-9]{14,19}$ ]]
  k=(kubectl --context "$ACK_CONTEXT")
  policy=logpolicies.logging.crolord.roliyal.com
  pipeline=clusteraliyunpipelineconfigs.telemetry.alibabacloud.com
  uid=$("${k[@]}" -n "$NS" get "$policy/$RUN" -o 'jsonpath={.metadata.uid}')
  rule_names=$("${k[@]}" -n "$NS" get "$policy/$RUN" -o 'jsonpath={.status.pipelines[*]}')
  read -ra rules <<< "$rule_names"
  "${k[@]}" -n "$NS" delete "$policy/$RUN" "deployment/$RUN"
  for rule in "${rules[@]}"; do
    [[ $rule =~ ^crolord-lp-[a-f0-9]{20}-(stdio|file-0)$ ]]
    owner=$("${k[@]}" get "$pipeline/$rule" \
      -o 'jsonpath={.metadata.annotations.logging\.crolord\.roliyal\.com/policy-uid}')
    [[ $owner == "$uid" ]]
    "${k[@]}" delete "$pipeline/$rule"
  done
)
```

若中途失败、策略还未创建，可以单独删除运行输出中这次的测试 Deployment。SLS 项目中如仍有以本次 `crolord-lp-…` 命名的 Sidecar 专用机器组，可确认名称及无关联采集规则后在控制台清理，公用 DaemonSet 机器组需保留。
