# CROLordLogPolicy

CROLord LogPolicy 0.3.8 在现有硅谷 ACK Worker 上复用 `kube-system/loongcollector-ds`。容器运行时写入节点 tmpfs。应用文件目录使用有容量上限的 `emptyDir.medium: Memory`，采集器的发送缓冲也使用 tmpfs。LoongCollector 经同地域内网将日志送到 SLS。

本包面向已登记的两个或更多共享 Worker 和 LogPolicy 纳管的业务 Deployment。节点上的其他 CRI 标准流也使用节点同一块 `/var/log/pods` tmpfs。采集器诊断日志、系统日志和切换前的历史日志各自遵循原有配置。验收沿用 ACK 托管组件的鉴权方式。RRSA 属于独立的认证要求。

## 获取代码

```bash
git clone https://github.com/Roliyal/CROLordLogPolicy.git
cd CROLordLogPolicy
```

部署可以使用已存在的 0.3.8 Controller 镜像，或运行 `bash deploy.sh build` 从源码构建。[NGINX 示例](nginx-example/README.md)覆盖标准流、文件日志和 SLS 前后对照。

## 目录

| 路径 | 用途 |
|---|---|
| `crolord-logpolicy-0.3.8/` | Controller Go 源码、CRD、两个 Helm Chart、平台和节点工具以及上游测试 |
| `deploy.sh` | 构建、推送、部署 CRD 和 Controller、接入及只读检查 |
| `verify-demo.sh` | 在两个共享节点生成日志标记并查询 SLS |
| `platform-values.example.yaml` | 首次安装可采用的平台 values |
| `examples/shared-streams.yaml` | 接入既有 Deployment 的 stdout 和 stderr |
| `examples/shared-files.yaml`、`examples/logpolicy.yaml` | 标准流与应用文件，分别用于 App Chart 和直接提交 CRD |
| [nginx-example/](nginx-example/README.md) | NGINX 双节点基线和 LogPolicy，逐 Pod 发送 HTTP 请求，并查询 SLS 标记 |
| `EXISTING-WORKERS.md` | 对现有节点做挂载切换、启动后核验、登记和退出 |

## 1. 确定环境

- 硅谷 ACK、现有 Linux Worker、已安装 LoongCollector DaemonSet 和 ACK LoongCollector Operator。能够读取目标机器组和采集规则。共用节点仍承载原应用，选择两台符合条件的 Worker 并预留 rollout 容量。
- 同账号、同地域 SLS Project 和 Logstore。SLS 查询验证使用已授权的阿里云 CLI profile 和索引能力。应用日志由 ACK 托管采集链路写入 SLS。
- 管理终端具备 `kubectl`、Helm 3.17+、Bash、Python 3.9+ 和 `jq`。自行构建还需要 Go 1.26+ 或官方 Go 构建容器、Docker Buildx，以及到目标 ACR 和构建依赖源的连通性。ACK 必须能拉取 Controller 镜像。
- 由有权安装集群 CRD、RBAC 和准入规则的平台管理员运行平台命令。应用发布身份需要在目标命名空间写入 LogPolicy 和 Helm 发布记录。双节点验收还需要创建测试命名空间、更新测试文件证明和查询 SLS 的权限。
- 节点当前启动周期已经核验 CRI 和缓存目录为 tmpfs、swap 未启用。新建或替换节点以及宿主机重启后重新核验。改造前按 [存量节点运行手册](EXISTING-WORKERS.md) 逐台维护。

```bash
export KUBECONFIG="$HOME/.kube/ack-us-west-1.yaml"
export ACK_CONTEXT='your-ack-context'
export SLS_PROJECT='your-us-west-project'
export SLS_LOGSTORE='your-logstore'
NODE_A='worker-a'
NODE_B='worker-b'

kubectl config get-contexts
kubectl --context "$ACK_CONTEXT" get nodes "$NODE_A" "$NODE_B" -o wide
kubectl --context "$ACK_CONTEXT" -n kube-system get ds loongcollector-ds
kubectl --context "$ACK_CONTEXT" get crd clusteraliyunpipelineconfigs.telemetry.alibabacloud.com
```

替换示例值后保存。本包共享流程面向硅谷。其他地域需要重新核对 Controller Chart 与实际 ACK 和 SLS 环境。

## 2. 构建和推送

首次从仓库拉取后，运行构建脚本生成 Controller 二进制和 Chart。推送前会校验两个架构的二进制。

```bash
bash deploy.sh build
export CONTROLLER_REPOSITORY='your-instance-registry-vpc.us-west-1.cr.aliyuncs.com/sls/crolord-logpolicy-controller'
docker login "${CONTROLLER_REPOSITORY%%/*}"
CONTROLLER_IMAGE=$(bash deploy.sh push)
export CONTROLLER_IMAGE
```

`build` 运行 Go 测试、生成 amd64 与 arm64 Controller、验证两类 Chart 并打包。产物位于 `crolord-logpolicy-0.3.8/dist/` 和 `crolord-logpolicy-0.3.8/helm/`。已有同版本镜像时可直接设置其完整 `registry/repo@sha256:…` 引用。镜像仓库和命名空间按 ACR 实例配置预先准备。需要分发两个 Chart 时，先登录 Helm Registry，再给 `deploy.sh push` 设置 `CHART_OCI_TARGET=oci://你的仓库域名/命名空间`。本地安装直接使用包内 Chart。

## 3. 安装 CRD 和 Controller

```bash
bash deploy.sh guard --apply
bash deploy.sh check "$NODE_A" "$NODE_B"
bash deploy.sh install
```

`guard` 读取 LoongCollector 的真实模板并生成准入规则。使用 `--apply` 时先做服务端 dry-run，再安装 ValidatingAdmissionPolicy 和绑定。采集器升级若改变缓存或宿主机挂载契约，先核对新路径的实际介质，再更新准入规则。

`install` 在 Helm 前预演并应用 `deploy/crd.yaml`，等待 CRD 建立，再滚动部署 Controller，最后检查 Deployment 和 Lease。API 为 `logging.crolord.roliyal.com/v1alpha1`，资源为 `LogPolicy`。升级保留既有 Helm values 作为基线，再叠加显式输入的镜像和 SLS 目的地。现有策略已绑定的目的地沿用原值。首次安装可选 `PLATFORM_VALUES=./platform-values.example.yaml`。升级前记录原 revision 和自行设置的 values。

手工部署 CRD 时使用同一个文件和 context。

```bash
CRD=crolord-logpolicy-0.3.8/deploy/crd.yaml
kubectl --context "$ACK_CONTEXT" apply --server-side --dry-run=server -f "$CRD"
kubectl --context "$ACK_CONTEXT" apply --server-side -f "$CRD"
kubectl --context "$ACK_CONTEXT" wait --for=condition=Established \
  crd/logpolicies.logging.crolord.roliyal.com --timeout=60s
```

## 4. 验证底座和接入业务

先验收标准流。已安装阿里云 CLI 的 SLS 插件时，运行下面的命令。脚本读取当前 Controller 的 SLS 目的地。若 Worker 无法拉取默认测试镜像，用 `--image` 指定 ACK 可拉取且包含 `/bin/sh`、`awk`、`grep`、`stat` 的镜像。

```bash
SLS_PROFILE='your-existing-profile'
bash verify-demo.sh --node "$NODE_A" --node "$NODE_B" --profile "$SLS_PROFILE"
bash verify-demo.sh --node "$NODE_A" --node "$NODE_B" --profile "$SLS_PROFILE" --files
```

测试创建独立命名空间和两副本 Deployment，逐节点对照原生 Pod 日志、应用和采集器看到的 tmpfs 文件、Operator 已确认的内网规则和 SLS 唯一标记。两台节点源 Pod 替换后各有一个 Ready 副本。测试结束按 UID 清理其资源，测试生成的 SLS 日志由目标 Logstore 的保留策略处理。默认还原临时文件证明。为业务启用 DaemonSet 文件采集时，可在文件验证命令加 `--record-file-proof`。成功后保留本次启动的文件可见性证明。节点重启或采集挂载变更后重新验收。

复制所需的 values 示例为 `app.values.yaml`，填写真实 Deployment、节点名和实际容器名。文件模式需要应用自己写入声明的日志目录。准备接管现有目录时，确认它适合由空卷挂载，并且应用进程可以写入它。文件容量要留出应用运行内存。每个 Deployment 对应一个 LogPolicy，已有日志采集配置应核对重叠源。

```bash
APP_NS='my-app'
APP_RELEASE='my-app-logs'
cp examples/shared-streams.yaml app.values.yaml
# 编辑 app.values.yaml。文件模式以 examples/shared-files.yaml 为模板
bash deploy.sh attach "$APP_NS" "$APP_RELEASE" app.values.yaml
bash deploy.sh verify "$APP_NS" "$APP_RELEASE"
```

直接提交 CRD 时先复制 `examples/logpolicy.yaml`，替换命名空间、目标 Deployment、节点名和文件参数，再执行 `kubectl --context "$ACK_CONTEXT" apply -f app.logpolicy.yaml`。同一应用只采用一种发布方式。滚动发布需已有 Ready 副本、有效探针、`maxUnavailable: 0`、`maxSurge >= 1` 和额外 Pod 资源。跨节点分布由 Deployment 的拓扑或亲和设置决定。

## 5. 验收业务

策略的 `StorageReady`、`PipelinesReady`、`TemplateApplied` 和 `Ready` 应在当前代全部为 True。核对应用 rollout 完成、预期副本位于已核验节点。通过应用真实入口写入唯一的 stdout、stderr 和文件标记。标准流先在 ACK 或 `kubectl logs` 核对，文件标记在实际容器挂载及 SLS 核对。最终查询应在目标 Logstore 找到三类正文。采集规则 `Ready` 表明配置已生效。

按业务峰值评估两块宿主机 tmpfs、应用卷、轮转、inode 和内存。在独立环境演练 SLS 短时故障和恢复，记下补发缺口与重复。宿主机重启、Pod 被移除及内存缓存耗尽会带来未送达日志的丢失风险。现有双节点验收覆盖正常投递，长时间断网后的补发待单独验证。

## 6. 回退

应用回退时先删除对应 LogPolicy，停止该策略的协调，再通过业务发布流程恢复原 Deployment 清单并等待 rollout，最后移除该策略独占的 `ClusterAliyunPipelineConfig`。清理前记录策略 UID，逐条核对规则注解 `logging.crolord.roliyal.com/policy-uid`。机器组可能由多个应用共享。App Chart 指定了 keep，卸载 Helm release 后可能仍需显式删除策略。策略规格不可变，调整模式、文件路径或节点名单走回退和重新接入。

平台回退先确认先前 Helm revision，并解除旧 Controller 无法识别的新策略，再使用 `helm rollback crolord-logpolicy <revision> -n crolord-logpolicy-system --kube-context "$ACK_CONTEXT" --wait`。独立应用的 CRD 需要单独评估兼容性与影响。宿主机回退按 [存量节点运行手册](EXISTING-WORKERS.md) 执行。

## 参考

- [CROLord 0.3.8 共享节点升级说明](crolord-logpolicy-0.3.8/UPGRADE-0.3.8.md)
- [Kubernetes 容器日志架构](https://kubernetes.io/docs/concepts/cluster-administration/logging/)
- [Kubernetes emptyDir 和内存卷](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir)
- [阿里云 LoongCollector 运行管理](https://help.aliyun.com/zh/sls/loongcollector-management-kubernetes)
- [阿里云 AliyunPipelineConfig 参数](https://help.aliyun.com/zh/sls/kubernetes-cr-parameter-description)
- [Helm CRD 管理](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/)
