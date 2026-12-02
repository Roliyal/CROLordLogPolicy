# 在现有 ACK Worker 上使用双节点共享策略

0.3.8 增加 `LogPolicy.spec.sharedNodes`。列表可填 2 至 16 个已配置并核验 tmpfs 的共享 Worker。Controller 在提交 Deployment 变更前，逐台核对当前启动的存储证明、原有节点约束和 LoongCollector。应用采用已有副本数、滚动策略、亲和性和拓扑分布。旧 `sharedNode` 继续绑定原节点，未指定共享节点的策略继续使用专用池。

## 构建发布产物

在装有 Helm 3.17 或更新版本的 Linux 终端解压后运行。

```bash
bash deploy/build-release.sh
```

构建入口运行 Go 测试、编译 amd64 和 arm64 Controller、检查两种共享策略的 Chart 渲染并打包。使用本机 Go 1.26 或更新版本，也可通过 Docker 运行 `golang` 构建镜像。源码包内的 `dist/` 和 `helm/` 由这一步生成。构建需要访问 Go 依赖源，使用 Docker 时还需访问构建镜像仓库。

## 升级既有 Helm Release

通过当前 ACR 发布流程，把两个新 Chart 推送至 ACR OCI 仓库并读回核验。用现有 ACR 登录发布 Controller，采用输出的镜像 digest。先核对当前 kubeconfig 和现有 Release 的命名空间，再执行下面的命令。

```bash
image=$(bash deploy/push-image.sh "$CONTROLLER_REPOSITORY") &&
kubectl apply --server-side --dry-run=server -f deploy/crd.yaml &&
kubectl apply --server-side -f deploy/crd.yaml &&
kubectl wait --for=condition=Established crd/logpolicies.logging.crolord.roliyal.com --timeout=60s &&
helm upgrade crolord-logpolicy ./helm/crolord-logpolicy-0.3.8.tgz \
  --namespace crolord-logpolicy-system --reuse-values \
  --set-string "controllerImage=$image" --atomic --timeout 10m &&
kubectl -n crolord-logpolicy-system rollout status deployment/crolord-logpolicy --timeout=2m
```

`CONTROLLER_REPOSITORY` 是现有 Controller 的 ACR 目标仓库路径。ACK 会沿用当前 Helm values 中的 SLS 目的地和采集器配置。Helm 升级单独处理 Controller，CRD 由前面的 `kubectl apply` 更新。升级前记录 Helm revision。若 Controller 升级失败，可通过 Helm 回退 revision。接入新策略后，回退到旧 Controller 前，按 README 的退回流程先撤销这些策略。

## 接入新应用

等真实 Deployment 上线并就绪后，以该应用的真实命名空间、名称和已核验节点填入 attach Chart values。

```yaml
workload: my-app
mode: DaemonSet
sharedNodes:
  - worker-a
  - worker-b
```

先用标准流验收，在 SLS 中查到两台 Worker 上的应用 stdout 和 stderr 标记。应用需要至少两个副本和适当的跨节点分布才能在两台 Worker 同时运行。节点故障后的调度还取决于可用容量、应用的拓扑及存储约束。接入声明的文件路径时，DaemonSet 文件采集还需要每台节点当前启动周期内的文件可见性证明。
