# CROLord LogPolicy 0.3.8

在已有 ACK 节点上启用 `sharedNodes`，以及从 0.3.7 构建和升级的步骤，见 [双节点共享升级](UPGRADE-0.3.8.md)。

继续使用现有单节点的测试集群见 [同节点挂载切换](node/EXISTING-NODE.md)。共享模式使用节点存储证明，不添加专用污点。

CROLord 的 Kubernetes 日志组件。平台用 Helm 安装一次。应用团队用同一个 Chart 填一个 Deployment 名称 `workload`，或填同命名空间内的名称列表 `workloads`。策略引用同一命名空间里的现有 Deployment，模板变化由 Kubernetes 滚动发布。

## 硅谷 ACK 生产部署

专用节点池支持[自动核验和登记](node/README.md#新建节点池并开启自动核验)。平台在 Helm 开启 `nodeAutoAttestation.enabled`，在 ACK 节点池配置一次引导脚本、专用标签和污点。扩容、替换和重启由探针与登记进程处理。0.3.6 还核对节点上的 LoongCollector 已就绪、缓存路径与节点证明一致，再标记新节点。自动管理的节点证明失效时撤销调度标签。共享测试节点继续使用已有证明。

多节点部署可以使用至少两台经过[内存日志核验](node/README.md)的专用节点，也可以用 `sharedNodes` 指定已核验的共享节点。给应用 Deployment 配置至少两个副本和跨节点分布，保留就绪探针及滚动发布策略。应用侧填写 `workload`，未配置共享节点时使用专用节点池。配置 `sharedNode` 的既有策略仍绑定原节点。

平台 Chart 的 `replicaCount` 默认是 1。生产环境的控制器可以设置为 2，调度器会把它们放到不同的可调度 Linux 节点。控制器通过安装命名空间内的 Kubernetes Lease 选主。主实例退出后，备用实例在锁到期后接管策略协调。LoongCollector 和已有采集规则独立于控制器运行。如果控制器也需要使用专用日志节点，在平台 Chart 设置 `tolerateDedicatedLogNodes=true`，并为业务和控制器预留调度容量。

接入业务前，运行 [生产预检](deploy/production-preflight.md)，再在每台日志节点执行 [容量检查](node/README.md)。使用符合实际峰值的日志速率演练 SLS 短时中断、恢复与轮转，用连续编号的标记核对到达时间、缺口和重复。首次放量用 DaemonSet 采标准流，声明的文件用 Sidecar。DaemonSet 文件模式需要对每台合格节点验证其当前启动周期内的内存卷可见性。

若组织另有临时 STS 准入要求，单独验收写入凭据来源、续期和网络依赖。业务 Chart 的配置以 Deployment、节点、采集路径和 SLS 目的地为主。在隔离环境中通过实际写入和服务端审计验证采集端身份。

## 应用接入

平台配置完成后，使用已有应用所在的命名空间和 Deployment 名称。默认采集 stdout 和 stderr。

```bash
helm upgrade --install nginx-logs ./charts/attach -n my-app --set workload=nginx
kubectl -n my-app get logpolicy
```

同一个命名空间内有多个应用时，创建 `apps.yaml`：

```yaml
workloads: [nginx, orders, payment]
```

```bash
helm upgrade --install app-logs ./charts/attach -n my-app -f apps.yaml
kubectl -n my-app get logpolicy -l app.kubernetes.io/instance=app-logs
```

每个应用生成独立的 LogPolicy，日志进入平台默认的 SLS Logstore。不同命名空间各自运行一次命令。批量接入的是原生标准流。有实际文件要采集的应用，可单独通过下面的文件示例接入。给列表增加应用时可以升级同一个 Release。移除列表项或卸载 Release 会保留已经生效的策略，停采按本文的退回流程处理。每个 Deployment 只能由一个 LogPolicy 管理，已接入的应用沿用原策略，避免用单个 Release 和批量 Release 重复接入。

## 工作方式

| 数据 | DaemonSet 模式 | Sidecar 模式 |
|---|---|---|
| 应用 stdout 和 stderr | 节点容器运行时将标准流写入已核验的 CRI 内存日志目录，现有 LoongCollector DaemonSet 用 `input_container_stdio` 读取 | 同样由既有 DaemonSet 采集原生标准流 |
| 声明的应用文件 | 应用目录绑定有上限的 Memory `emptyDir`，在已核验挂载传播的节点上由 DaemonSet 用容器发现读取 | 在原 Pod 中添加 LoongCollector Sidecar，只读共享应用 Memory `emptyDir` |
| ACK 的 Pod 日志页 | 读取原生 CRI stdout/stderr | 读取原生 CRI stdout/stderr |
| 查看应用文件和历史日志 | 在 SLS 查看采集记录 | 在 SLS 查看采集记录 |

应用 stdin 继续用于输入。文件记录进入 SLS，将独立文件出现在 ACK 原生日志页需要应用自己另行输出到 stdout。应用镜像、启动命令和标准流连接由原 Deployment 提供。此组件对旧版 `PodMemoryLogPolicy`、候选 Deployment、Service 和已安装采集组件保留当作既有资源，迁移时由其原发布流程处理。

本版 Sidecar 为混合路由配置。Aliyun 文档的 Sidecar 安装模式按 Pod 内共享文件卷采集。这一实现让它接手文件，把原生标准流留给 DaemonSet，避免为业务 Pod 挂载节点整个日志目录或运行时套接字。DaemonSet 文件模式需要已验证的节点可见挂载，使用默认 DaemonSet 的节点须先现场验证实际可读性与 SLS 采集。两种模式的 SLS 控制面通过 ACK 同地域、同主账号身份配置，数据 Endpoint 为 `us-west-1-intranet.log.aliyuncs.com`。

- [Kubernetes 原生日志读写和 kubelet 日志目录](https://kubernetes.io/docs/concepts/cluster-administration/logging/)
- [阿里云 LoongCollector 两种安装模式](https://www.alibabacloud.com/help/zh/sls/loongcollector-installation-kubernetes-1)
- [阿里云对 DaemonSet emptyDir 访问的说明](https://www.alibabacloud.com/help/zh/sls/what-do-i-do-if-an-error-occurs-when-i-use-logtail-to-collect-logs-from-containers)
- [阿里云 AliyunPipelineConfig 参数](https://www.alibabacloud.com/help/zh/sls/kubernetes-cr-parameter-description)

## 平台部署前置条件

1. 硅谷 ACK 管理集群已安装 LoongCollector DaemonSet 和 AliyunPipelineConfig Operator，并有权限管理目标 SLS Project 的采集规则。机器组默认自动关联，由 Operator 按规则处理缺失的机器组。要使用指定的自定义组时，再设置 `machineGroup`。
2. 在专用 ACK Linux ECS 节点池准备 [节点内存日志](node/README.md)，或在维护窗口按 [同节点挂载切换](node/EXISTING-NODE.md) 准备已批准的共享节点。CRI 和采集缓存使用限额 tmpfs。节点宿主机开启 swap 或无法验证当次启动的节点证明时，策略停在存储预检。
3. 复用适配当前 DaemonSet 的两个准入保护规则。安装新节点池时按节点文档生成，现有同一采集器的保护规则可以复用。DaemonSet 采集文件时运行额外的[真实挂载验证](#daemonset-文件卷验收)。
4. 涉及切换的源 Deployment 已完成当前 rollout，采用有效的 `maxUnavailable: 0` 和 `maxSurge >= 1`。预留额外 Pod 所需资源。模板变化由原 Deployment 生成替代 Pod，单个正在运行的 Pod 的容器及挂载由已创建的镜像运行配置决定。
5. Sidecar 模式使用 Kubernetes 原生可重启 init 容器，目标集群须支持该特性。商业镜像配置、Sidecar 安全上下文及命名空间准入规则必须允许该容器。平台提供已验证的镜像 digest 和 SLS 账号 UID。UID 用于标识账号；没有 AccessKey 字段。真实商业镜像认证方式、短期 STS 与 IMDS 约束按集群验收要求现场验证。
6. 给应用发布身份授予同命名空间的 LogPolicy 写权限。提交策略意味着同意更新该命名空间的目标 Deployment 模板。检查该应用是否已有覆盖相同流或文件路径的采集配置。组件自己的两种路由互斥，现有第三方规则遵循各自的过滤配置。

## 从 0.3.4 或 0.3.5 升级

0.3.6 沿用现有 CRD、应用 Chart 的 values 和 SLS 配置。Controller 默认滚动升级。单副本先起新 Pod，双副本在两台节点间逐次替换。就绪状态与 Lease 持有者分别检查。策略协调可能等待 Lease 转移，已有采集由 LoongCollector 继续执行。

下面是现有共享单节点集群的升级命令。已经准备好生产节点池并有两台可用节点时，可以加 `-f examples/production-platform-values.yaml`，启用双副本和自动核验。生产节点容量或缓存路径与默认配置不同时，在平台 values 中明确提供与节点池一致的参数。

```bash
(
  set -euo pipefail
  cd /crolord-logpolicy-0.3.8
  export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"

  IMAGE=$(bash deploy/push-image.sh example-registry-vpc.us-west-1.cr.aliyuncs.com/sls/controller)
  helm upgrade crolord-logpolicy ./helm/crolord-logpolicy-0.3.8.tgz \
    -n crolord-logpolicy-system --reuse-values \
    --set-string controllerImage="$IMAGE" --wait --timeout 5m
  kubectl -n crolord-logpolicy-system rollout status deployment/crolord-logpolicy
  kubectl -n ack-sls-online-demo describe logpolicy logdemo-logs
)
```

`--reuse-values` 保留现有 Release 的 SLS 目的地与 Sidecar 配置。Controller 升级后继续处理现有 LogPolicy，在预检通过后才更新业务 Pod 模板。用 `kubectl -n crolord-logpolicy-system get lease crolord-logpolicy` 检查锁持有者。若策略仍在 `WaitingForVerifiedStorage`，按状态消息及 [节点核验步骤](node/README.md#核验并标记节点) 检查当前集群。

从 0.3.3 或更早的无 Lease Controller 直接升级时，首次加 `--set updateStrategy=Recreate`，让旧实例先退出。之后显式设置 `--set updateStrategy=RollingUpdate` 可恢复默认策略。若直接退到 0.3.3，先将 Controller Deployment 副本数缩到零并确认 Pod 均已退出，再执行 `helm rollback`。

0.3.5 和手工登记留下的专用节点证明都没有自动管理标记。确需交给 0.3.6 续期和撤销时，在 Helm 加 `--set nodeAutoAttestation.adoptLegacyAttestations=true`，登记进程会在新核验与 LoongCollector 检查通过后接管这些证明。共享节点继续走原来的核验路径。启用自动核验前后均可通过原命令查询业务日志和 SLS 到达记录。

## 平台一次性安装

解压后进入本目录。使用 Helm 3.17 或更高版本、`kubectl` 和可访问镜像仓库的 Docker Buildx。以下命令直接读取本地 Chart，镜像仍从你指定的镜像仓库拉取。用示例 ACR 仓库时，确认 ACK ACR 免密组件覆盖 `crolord-logpolicy-system/crolord-logpolicy`。

```bash
export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"
k=(kubectl --kubeconfig "$KUBECONFIG")
"${k[@]}" get nodes -L topology.kubernetes.io/region
"${k[@]}" -n kube-system get daemonset loongcollector-ds
"${k[@]}" get crd clusteraliyunpipelineconfigs.telemetry.alibabacloud.com

IMAGE=$(bash deploy/push-image.sh example-registry-vpc.us-west-1.cr.aliyuncs.com/sls/controller)
test -n "$IMAGE" &&
  helm upgrade --install crolord-logpolicy ./charts/crolord-logpolicy \
    -n crolord-logpolicy-system --create-namespace --wait --timeout 5m \
    --set-string controllerImage="$IMAGE" \
    --set-string defaults.project=example-project \
    --set-string defaults.logstore=example-logstore
```

生产持续发布时把这些值保存在平台的 `platform-values.yaml`，按 [Controller Chart](charts/crolord-logpolicy/README.md) 管理。启用 Sidecar 文件模式时，另配 `sidecar.image` 与数字 `sidecar.accountId`，从已验收的镜像和账号获取。默认目的地首次通过策略的存储预检后固定，平台修改默认值只影响尚未绑定目的地的新策略。在不同 SLS Project 接入时，核对目标 Project 中实际关联的机器组和心跳。若当前已有 `0.2.0` 清单安装，按 [接管步骤](charts/crolord-logpolicy/README.md#upgrading-a-020-manifest-installation) 先升级 CRD 再采用 Helm 管理。

工作负载通过存储预检后，Controller 优先读取已安装的 DaemonSet 和正常采集 Pod 的 `ALICLOUD_LOG_DEFAULT_MACHINE_GROUP`。阿里云 Operator 按该名称在目标 Project 创建缺失的标识型机器组并绑定采集规则。读取不到一致的名称时，Controller 将选择交给 Operator，并核验其回报的集群默认组。没有匹配的 Operator 确认时策略等待采集规则生效。用下面命令可看到请求组、Operator 解析后的组以及状态。

```bash
kubectl get clusteraliyunpipelineconfigs.telemetry.alibabacloud.com \
  -o 'custom-columns=RULE:.metadata.name,PROJECT:.spec.project.name,REQUESTED:.spec.machineGroups[*].name,APPLIED:.status.lastAppliedConfig.machineGroups[*].name,OK:.status.success'
```

如果 `/var/log/pods` 或实际采集器缓存仍在 `ext4` 上，策略会停在存储预检。节点仍须按 [节点准备](node/README.md) 核验 `tmpfs`。先检查 SLS 的机器组心跳，再用业务标记验收收数。

## 应用文件日志

以下 `nginx-file-values.yaml` 假设 Nginx 已经写入真实文件 `/var/log/nginx-app/access.log`。按实际容器名称和日志目录填写，目录由有上限的 Memory `emptyDir` 提供。日志路径如果原来只是指向 stdout 的符号链接，只采 stdout 即可。

```yaml
workload: nginx
mode: Sidecar
files:
  - container: nginx
    directory: /var/log/nginx-app
    pattern: access.log
    sizeLimit: 32Mi
```

未填写时，文件匹配为 `*.log`，目录容量为 `32Mi`。文件卷容量计入写入容器的内存压力。为应用工作集和日志留余量，声明的文件卷容量合计达到有配置的应用内存上限时策略拒绝更新。应用应按业务速率做日志轮转并监测容量。若 DaemonSet 的文件挂载已通过平台验收，可用 `mode: DaemonSet`。本版目标限定 Deployment。策略规格不可变，给已接入应用改模式或路径要经过退回和重接流程。

```bash
helm upgrade --install nginx-logs ./charts/attach -n my-app -f nginx-file-values.yaml
kubectl -n my-app describe logpolicy nginx-logs
kubectl -n my-app wait --for=condition=Ready logpolicy/nginx-logs --timeout=10m
```

策略显示 `StorageReady`、`PipelinesReady`、`TemplateApplied` 和 `Ready`。收到证据时用同一个业务标记核对 `kubectl logs` 或 ACK 原生日志页、从主机 `crictl inspect` 得到的真实 CRI 文件类型、应用文件卷类型和 SLS 中的正文。Ready 表示工作负载与规则已达到控制器检查条件，SLS 到达以收数为准。

## OOM 和异常交付

| 故障 | 收数验收与边界 |
|---|---|
| 应用容器 OOM，Pod 和节点仍在 | 已写出的 stdout/stderr 仍可由节点采集器读取。文件 `tmpfs` 在同一 Pod 的容器重启间保留。用 `kubectl logs --previous` 和 SLS 唯一标记验收 |
| 正常发布或 Pod 正常终止 | Sidecar 在应用容器退出后收到 TERM 并请求 LoongCollector 全量排空。Pod 终止宽限期至少 120 秒，由进程共享。正处理中断和远端阻塞仍可能留下未发送记录 |
| 采集器重启或 SLS 短时间不可达 | 受源日志轮转、缓存容量和故障持续时间限制，恢复可能重采，也可能有缺口。Sidecar 检查点每 60 秒记录在 Pod 的 `tmpfs` |
| Pod 强制删除、整 Pod 被驱逐、节点丢失 | 已到 SLS 的记录可查，仍在本地内存的未送达记录可能丢失。应用用户态还未写出的缓冲也无法在 OOM 后恢复 |

通过 [OOM 验收](tests/oom/README.md) 在独立测试命名空间制造一次有容器内存限制的真实 OOM。分别查到 ACK 的上一实例 stdout/stderr 和 SLS 的三条故障标记，才算端到端通过。Helm 安装不会触发该测试。批量应用上线前，用实际流量和日志量验证内存、轮转与采集容量。

- [Kubernetes 容器崩溃与 emptyDir 生命周期](https://kubernetes.io/docs/reference/storage/volume-types/#emptydir)
- [LoongCollector 采集异常及恢复](https://www.alibabacloud.com/help/zh/sls/loongcollector-collection-exception-troubleshooting)

## DaemonSet 文件卷验收

官方安装的 DaemonSet 默认行为以实际挂载为准。请用管理员已创建的测试 Pod，挂载一个 Memory `emptyDir` 并写入不带凭证的唯一标记。以下变量都指向本次测试 Pod 和同一节点上其 DaemonSet 采集器。下例是标准 kubelet 根目录；改变过根目录、collector mount 或运行时位置的节点需使用实际路径。

```bash
NODE=$("${k[@]}" -n "$PROBE_NS" get pod "$PROBE_POD" -o jsonpath='{.spec.nodeName}')
POD_UID=$("${k[@]}" -n "$PROBE_NS" get pod "$PROBE_POD" -o jsonpath='{.metadata.uid}')
FILE="/logtail_host/var/lib/kubelet/pods/$POD_UID/volumes/kubernetes.io~empty-dir/$PROBE_VOLUME/$PROBE_FILE"

"${k[@]}" -n kube-system get pod "$COLLECTOR_POD" -o wide
"${k[@]}" -n kube-system exec "$COLLECTOR_POD" -c loongcollector -- sh -ec \
  'test "$(stat -f -c %T "$1")" = tmpfs; grep -Fx -- "$2" "$1"' _ "$FILE" "$PROBE_MARKER"
```

只有 Pod 位于同一个节点、路径为 tmpfs 且采集器读到标记时才记录本次启动的证据：

```bash
NODE_INFO=$("${k[@]}" get node "$NODE" -o jsonpath='{.status.nodeInfo.bootID}{"|"}{.metadata.resourceVersion}')
IFS='|' read -r BOOT RV <<< "$NODE_INFO"
"${k[@]}" annotate node "$NODE" --overwrite --resource-version="$RV" \
  "logging.crolord.roliyal.com/ds-files-boot-id=$BOOT"
```

更换节点、重启或改变 DaemonSet 挂载前重新验证。证据通过后先用新示例检查实际 SLS 文件记录。单节点新副本调度不成功时，滚动更新会等待，原可用 Pod 继续运行。

## 退回原发布配置

在应用发布流程中恢复先前 Pod 模板，顺序是先停止该 LogPolicy 的协调，再恢复模板，待 Pod 更新后清理该策略独占的 SLS 规则及机器组。删除策略时 Controller 保留现有工作负载模板与 SLS 配置。配置修改与节点日志淘汰都可能导致未发送记录丢失，容量和重启故障须按业务需求验证。当前已安装的旧 demo 可保留作对照，原路线迁移另行验收。
