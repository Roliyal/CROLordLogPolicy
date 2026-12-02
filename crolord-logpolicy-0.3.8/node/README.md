# CROLord LogPolicy 节点准备与核验

这些步骤用于新建的专用 ACK ECS 节点池。节点镜像使用 systemd 管理 `containerd.service` 和 `kubelet.service`，实例预自定义数据在宿主机挂载命名空间执行。脚本针对标准 CRI 日志路径 `/var/log/pods`。定制 kubelet 日志目录的节点需另行验证。ContainerOS 3.5 起的预自定义数据运行在 bootstrap 容器中，本包的节点初始化不支持这条路径。请选择符合宿主机执行条件的 ECS Linux 镜像。[ContainerOS 版本说明](https://www.alibabacloud.com/help/en/ack/ack-managed-and-ack-dedicated/user-guide/containeros-release-record)

## 新建节点池并开启自动核验

查看 ACK DaemonSet 的采集器挂载路径：

```bash
kubectl -n kube-system get daemonset loongcollector-ds \
  -o 'jsonpath={range .spec.template.spec.containers[?(@.name=="loongcollector")].volumeMounts[*]}{.name}{"\t"}{.mountPath}{"\n"}{end}'
```

0.3.2 将辅助挂载 `/var/run/` 按 `/var/run` 校验。采集器缓存、宿主日志、节点证明和准入保护仍须通过后续检查。[ACK LoongCollector 运行管理](https://www.alibabacloud.com/help/zh/sls/loongcollector-management-kubernetes)

1. 在实际运行的 LoongCollector DaemonSet 中确认 `LOONG_BUFFER_FILE_PATH` 所在的容器卷挂载及其宿主机 `hostPath`。官方示例对应宿主机 `/var/lib/kube-system-logtail-ds/checkpoint`。将实际路径作为 `CACHE_PATH`。[LoongCollector 运行管理](https://help.aliyun.com/en/sls/loongcollector-management-kubernetes)
2. 为新池配置标签 `memorylogs.example.com/pool=dedicated` 和污点 `memorylogs.example.com/ram-logs=required:NoSchedule`。由核验组件添加已验证标签，节点池配置中省略该标签。把 [bootstrap.sh](bootstrap.sh) 内容放到节点池的**实例预自定义数据**，保留脚本开头的 shebang。脚本在独立 shell 作用域内运行，避免改变后续 ACK 初始化的 shell 选项和退出处理。实际路径或容量不同，可修改脚本开头的默认值。镜像需要 `systemctl`、`systemd-escape`、`findmnt`、`mountpoint`、`stat`、`pgrep` 等 Linux 工具。[ACK 节点池实例预自定义数据](https://help.aliyun.com/zh/ack/ack-managed-and-ack-dedicated/user-guide/create-a-node-pool/)
3. 如果用平台的受信初始化流程预装脚本，可以按下例传入实际路径。默认容量为 CRI 256 MiB、采集缓存 512 MiB，每个挂载有 65,536 个 inode。通过下例四个参数或环境变量 `CRI_MIB`、`CACHE_MIB`、`CRI_INODES`、`CACHE_INODES` 设置上限。根据每节点的峰值日志流量、轮转量和预期缓存量调整，再给业务、系统和采集进程留出内存。

```bash
sudo ./bootstrap.sh \
  --cache-path /var/lib/kube-system-logtail-ds/checkpoint \
  --cri-mib 256 --cache-mib 512 \
  --cri-inodes 65536 --cache-inodes 65536
```

`bootstrap.sh` 拒绝运行中的 kubelet、containerd 或 shim，也拒绝遮盖已有数据和覆盖不同的 systemd 配置。两个挂载单元每次挂载前检查目录及节点 swap。两项服务通过 `BindsTo`、`After` 和启动核验依赖实际挂载。启动策略仍依赖节点池配置和所选镜像的启动顺序。预脚本报告成功或节点显示 Ready，都不能代替下面的核验。[systemd 单元依赖](https://www.freedesktop.org/software/systemd/man/latest/systemd.unit.html)

平台侧在 **同一个** CROLord LogPolicy Helm Release 的 values 中开启一次自动核验。容量和缓存路径应与使用自动核验的节点池 `bootstrap.sh` 配置一致。

```yaml
nodeAutoAttestation:
  enabled: true
  adoptLegacyAttestations: false
  cachePath: /var/lib/kube-system-logtail-ds/checkpoint
  criMiB: 256
  cacheMiB: 512
  criInodes: 65536
  cacheInodes: 65536
```

ACK 扩容或重建实例后，核验 DaemonSet 自动部署到专用节点。它以只读方式检查 CRI 和缓存两个 `tmpfs`、配置的容量与 inode、宿主机 swap 和当前 Boot ID。独立的平台服务账号只采信该 DaemonSet 当前 Pod 的核验结果，校对 Node API 的 Boot ID 后更新存储证明。扩容、替换或重启后的正常流程无需逐台 SSH，也无需逐台运行证明脚本。节点池引导和自动核验都打开后，新节点的业务调度由现有保护标签约束。

0.3.6 只在同节点 LoongCollector 已就绪且缓存映射匹配时登记。登记后继续周期检查。发现 Boot ID 变化或可信探针明确报挂载异常时，会撤下自动登记的验证标签。采集器或探针暂时无法核验时留有宽限期，以免短时 API 或容器波动影响新 Pod 调度。撤标会影响后续调度，已有 Pod 可继续运行。节点引导的 systemd 检查继续作为容器运行时的启动前置条件。

启用 `adoptLegacyAttestations` 后，旧版自动或手工登记的专用节点，可在下一次通过核验时转入自动管理。升级后如果仍保留手工管理的专用节点，维持默认值 `false`。

自动核验需要允许受信平台命名空间内的探针 Pod 使用所列只读 `hostPath`。探针不挂载 Kubernetes ServiceAccount token。平台服务账号持有节点证明写权限，准入规则限制它只能更新专用节点的核验字段。把平台命名空间的工作负载写入权限留给平台管理员。节点上的宿主机检查与 LogPolicy 的实际采集器缓存、存储保护检查继续生效。

平台使用私有 ACR 镜像时，请让 ACK ACR 免密组件覆盖平台命名空间中的 `crolord-logpolicy-node-probe` 和 `crolord-logpolicy-node-attestor` ServiceAccount，或者沿用平台 Chart 的 `imagePullSecrets`。每台专用节点各运行一个只读探针，配置内存请求 16 MiB。集群另外运行一个证明登记 Pod。

如果使用 DaemonSet 采应用文件，仍需另行验证实际 LoongCollector 对 Pod 内存卷的可见性。自动登记的是节点日志和缓存挂载证明，不包含 `ds-files-boot-id`。

```bash
kubectl -n crolord-logpolicy-system get daemonset crolord-logpolicy-node-probe
kubectl -n crolord-logpolicy-system logs deployment/crolord-logpolicy-node-attestor
kubectl get nodes -L memorylogs.example.com/pool,sls-logs.node-restriction.kubernetes.io/verified
```

新节点长时间没有核验标签时，先看探针 Pod 的调度和挂载事件，再检查探针日志和上面的 attestor 日志。核验成功的日志会带上节点名。可以用以下命令核对 Kubernetes 报告的当前启动 ID 与已登记的证明是否相同。

```bash
kubectl get node "$NODE_NAME" -o 'jsonpath={.status.nodeInfo.bootID}{"\n"}{.metadata.annotations.memorylogs\.example\.com/boot-id}{"\n"}'
```

两种模式均由已有 LoongCollector DaemonSet 采集原生 stdout/stderr。DaemonSet 模式还会通过 `/logtail_host` 读取业务的文件内存卷。Sidecar 模式由同一业务 Pod 内的 LoongCollector 采集这些文件。两种模式都需要核验 CRI 日志位置和 DaemonSet 缓存，业务的标准输出保持可用 `kubectl logs` 或 ACK 容器组日志查看。

## 核验并标记节点（手动回退）

从可信运维通道在目标**宿主机**执行核验，保存 stdout 的 JSON。该 JSON 只包含文件系统类型、容量、路径、启动 ID 和 swap 状态。

```bash
sudo /usr/local/libexec/ack-memory-logs-verify --json
```

从已授权终端选择实际 kubeconfig context 和节点名，使用上一步可信输出。

```bash
bash node/attest-node.sh "$ACK_CONTEXT" "$NODE_NAME" < node-proof.json
```

脚本核对 Node 为 Ready Linux、携带专用污点，且 Node API 的 boot ID 与宿主机证据一致，再用单次带版本约束的 patch 写入调度标签及缓存路径。保持保护该标签所需的 NodeRestriction 配置，且只允许受信运维身份修改节点标签和注解。扩容、替换和重启后重新核验。[NodeRestriction 和节点隔离](https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/)

在首次启用 LogPolicy 前，用实际 DaemonSet 模板生成并验证存储保护规则。下例与 ACK 托管 LoongCollector 常见名称对应，变量以现网为准。

```bash
kubectl --context "$ACK_CONTEXT" -n "$COLLECTOR_NS" get ds "$COLLECTOR_NAME" -o json |
  python3 deploy/render-collector-storage-guard.py --container "$COLLECTOR_CONTAINER" \
    --host-cache-path "$CACHE_PATH" > collector-storage-guard.json
kubectl --context "$ACK_CONTEXT" apply --dry-run=server -f collector-storage-guard.json
kubectl --context "$ACK_CONTEXT" apply -f collector-storage-guard.json
```

确认 LoongCollector DaemonSet 能容忍专用污点，且在节点上的 Pod 已就绪。核对实际容器标准流写入 `/var/log/pods`，例如在宿主机针对该节点的一个测试容器执行 `sudo crictl inspect CONTAINER_ID | jq -r .status.logPath`。LoongCollector 进程的缓冲卷应映射到刚验证的宿主路径。对已设为不可调度的节点，完成核验后放行业务。[DaemonSet 调度](https://kubernetes.io/docs/concepts/workloads/controllers/daemonset/)

```bash
kubectl --context "$ACK_CONTEXT" -n "$COLLECTOR_NS" get pods -o wide --field-selector "spec.nodeName=$NODE_NAME"
kubectl --context "$ACK_CONTEXT" uncordon "$NODE_NAME"
```

验收至少包含正常写入、SLS 暂时不可用、节点重启、节点扩容、tmpfs 字节与 inode 耗尽。监控两个 tmpfs 的容量和节点可用内存。将 CRI 日志目录放在独立文件系统后，不能依赖 kubelet 的节点磁盘使用量来覆盖它。不要启用会把 tmpfs 内容交换到磁盘的节点 swap。[Kubernetes 日志架构](https://kubernetes.io/docs/concepts/cluster-administration/logging/) · [Linux tmpfs](https://www.kernel.org/doc/html/latest/filesystems/tmpfs.html)

## 检查节点当前用量

在 ACK 工作节点的宿主机终端运行。专用和共享节点都可用。采集器实际缓存路径不同时，通过 `--cache-path` 指定。

```bash
sudo bash node/check-capacity.sh --cache-path /var/lib/kube-system-logtail-ds/checkpoint
sudo bash node/check-capacity.sh --warn-percent 85
```

命令显示节点可用内存、swap 状态，以及两个挂载各自的已用字节、总字节、已用 inode 和 inode 上限。设置 `--warn-percent` 时，任一挂载的字节或 inode 达到该值即返回退出码 2。发现节点启用了 swap 或挂载不符合检查条件时返回 1。
