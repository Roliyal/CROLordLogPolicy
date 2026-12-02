# NGINX 接入前后验收

本演示在两台已登记的共享 Worker 上部署同一个 NGINX Deployment。`LogPolicy` 指向该 Deployment，由 CROLord LogPolicy 0.3.8 Controller 协调新 Pod 模板和采集规则。NGINX 配置、请求地址和接口行为在接入前后一致。原有文件目录先使用默认 `emptyDir`，接入后由 Controller 替换为容量为 `16Mi` 的 Memory `emptyDir`。两阶段均记录容器实际看到的文件系统。

| 请求 | 写入目标 | 实地核对方式 |
| --- | --- | --- |
| `/stdout?marker=...` | NGINX access log 写入 `/dev/stdout` | `kubectl logs` 和 SLS 标记 |
| `/stderr?marker=...` | NGINX access log 写入 `/dev/stderr` | `kubectl logs` 和 SLS 标记 |
| `/file?marker=...` | `/var/log/nginx-demo/access.log` | 容器中文件内容和 SLS 标记 |

`/stderr` 用于确定性验证 stderr 的传输。这一请求正常返回 HTTP 200。就绪探测走 `/healthz`，关闭 access log。请求从每个 Pod 内访问 `127.0.0.1:8080`，无需开放公网入口。

## 准备

从部署包根目录运行以下命令。平台已部署 CRD、Controller 及 LoongCollector，两台 Worker 均已登记。阿里云 CLI 的 SLS 插件和已有 profile 需要能够查询目标 Logstore 的 `content`。NGINX 使用 `nginx:1.28-alpine`。集群使用镜像代理时，替换 `nginx.yaml` 中的镜像为等价的 Alpine 版本。

```bash
set -euo pipefail
export ACK_CONTEXT='your-ack-context'
export NODE_A='worker-a'
export NODE_B='worker-b'
export SLS_PROFILE='your-existing-profile'
k=(kubectl --context "$ACK_CONTEXT")
ns=crolord-nginx-demo

bash deploy.sh check --files "$NODE_A" "$NODE_B"
```

如 `--files` 提示缺少本次启动周期的文件可见性证明，先完成部署包中的文件验收并保留证明，再重新预检。

```bash
bash verify-demo.sh --node "$NODE_A" --node "$NODE_B" \
  --profile "$SLS_PROFILE" --files --record-file-proof
bash deploy.sh check --files "$NODE_A" "$NODE_B"
```

## 接入前

使用新建的独立演示命名空间。`create namespace` 若返回已存在，先核对既有环境后再操作。

```bash
"${k[@]}" create namespace "$ns"
python3 nginx-example/demo.py render before | "${k[@]}" create -f -
"${k[@]}" -n "$ns" rollout status deployment/nginx-demo --timeout=3m
python3 nginx-example/demo.py probe before > before.json
python3 nginx-example/demo.py sls before.json > before-sls.json
```

`before.json` 记录两个 Pod 的节点、UID、`emptyDir` 配置、实测文件系统和每个源的 HTTP 状态与标记。`before-sls.json` 是对目标 Logstore 的实际查询结果。既有全局规则可能已经收录部分标记。按实际命中数记录基线，未命中只代表在本次观察窗口内未找到，不能据此断定整个集群没有采集。

## 接入后

`logpolicy.yaml` 中的 `targetRef` 选择同命名空间内的 `nginx-demo`。`mode: DaemonSet` 由现有 LoongCollector 采集标准流和声明的文件。`sharedNodes` 是已核验的可调度节点集合。`files` 管理 `nginx` 容器的 `/var/log/nginx-demo` 目录，并采集 `access.log`。SLS 目的地沿用平台默认配置。

```bash
python3 nginx-example/demo.py render policy | "${k[@]}" create --dry-run=server -f -
python3 nginx-example/demo.py render policy | "${k[@]}" create -f -
bash deploy.sh verify "$ns" nginx-logs
python3 nginx-example/demo.py probe after --baseline before.json > after.json
python3 nginx-example/demo.py sls after.json > after-sls.json
jq '{phase, matched, expected, rows}' after-sls.json
```

`probe after` 核对同一个 Deployment UID、两个 Pod UID 已更新、策略状态、每个 Pod 内的 `crolord-log-file-0`、`medium: Memory` 和实测 `tmpfs`。它会给每个 Pod 的三个入口各发一个唯一标记，共六条，并确认标准流和文件已在 Pod 内写出。`sls` 默认对接入后的标记等待 180 秒，六个唯一标记均在该 Logstore 的实际返回中匹配时退出成功，结果中的 `matched` 和 `expected` 均为 `6`。未全部查到时仍输出明细并返回非零退出码。可检查哪些来源迟到或缺失，再按需延长 `--timeout` 或重新发一轮新标记。

打开 SLS 的目标 Logstore，复制 `jq -r .query after-sls.json` 的输出，使用与 `queryFrom` 对应的时间范围。结果应能按本次的两个 Pod 和三个来源逐项对应。`queryEndpoint` 是验收工具查询时使用的入口。采集器的发送入口由 `deploy.sh verify` 检查，硅谷环境应为 `us-west-1-intranet.log.aliyuncs.com`。

## 清理

仅在本次创建的演示命名空间运行。记录对应 UID 后删除策略和该测试的 Deployment，再逐条核对由该 UID 创建的集群级采集规则。清理规则时保留 ACK 共享机器组、Logstore 及其他应用规则。

```bash
policy_uid=$(jq -er .policyUID after.json)
test "$policy_uid" = "$("${k[@]}" -n "$ns" get logpolicy nginx-logs -o jsonpath='{.metadata.uid}')"
"${k[@]}" -n "$ns" delete logpolicy nginx-logs
"${k[@]}" -n "$ns" delete deployment nginx-demo
"${k[@]}" get clusteraliyunpipelineconfigs.telemetry.alibabacloud.com -o json |
  jq -r --arg uid "$policy_uid" '.items[] | select(.metadata.annotations["logging.crolord.roliyal.com/policy-uid"] == $uid) | .metadata.name'
```

按上一步列出的且经复查的名称逐条删除规则。确认命名空间只有本次演示资源后，删除 `crolord-nginx-demo`。

## 本地验证

`local-evidence.txt` 来自题例配置的实际 NGINX 1.28.0 运行。两阶段均请求三个明确的日志入口。基线目录在本地 ext4 文件系统上，GNU `stat -f` 显示为 `ext2/ext3`。另一个目录放在 `/dev/shm`，显示为 `tmpfs`。本地测试使用的命令如下。

```bash
python3 nginx-example/smoke-local.py --nginx nginx --before-dir . --after-dir /dev/shm
```

本地测试覆盖 NGINX 配置和 HTTP 到三类日志的路径。ACK 的滚动更新、挂载与 SLS 命中使用上面的实地验收命令取证。

- [NGINX access_log 配置参考](https://nginx.org/en/docs/http/ngx_http_log_module.html)
- [Kubernetes emptyDir](https://kubernetes.io/docs/concepts/storage/volumes/#emptydir)
