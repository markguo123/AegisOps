# 主机运维与 Sandbox 脚本执行

依赖[控制面执行契约](./02-Web平台服务拆分与运维控制面.md)。Runner 管理平台执行集群的隔离 Job；Host Executor 在已纳管主机上执行本机操作。平台下发的执行记录明确区分目标与运行身份，拒批或失败后不得改道。

## Receptor 接入与升级约束

平台与节点均原样运行上游发布的 Receptor。禁止 fork、维护补丁、嵌入内部包或依赖私有存储格式。平台适配器位于 Receptor 上层，通过公开接口提交、查询、取消和读取结果。节点端按固定工作类型调用独立的 AegisOps 执行程序，由它完成启动前授权和内容复核。

升级先验证公开接口、节点重连、在途作业查询和新旧版本短期共存。兼容性未经确认时，先暂停新投递，排空或核对在途作业，再按验证过的顺序升级。

### 选型 PoC 清单与 go/no-go

上游 Receptor 处于低维护状态，2.2 开工前必须先完成以下 PoC，全部通过才确认选型；任一项不满足且无配置级解法，即触发 no-go：

| 验证项 | 通过判据 |
|---|---|
| 固定工作类型白名单 | 节点只调用登记的 AegisOps 执行程序，其他工作类型拒绝 |
| 控制 socket 提交/查询/取消/读结果 | 适配器仅经公开接口完成四类操作，无需读内部状态文件 |
| 状态目录持久化恢复 | 平台 Pod 重建后按 unitId 查回在途与已完成作业 |
| 断线重连与补报 | 节点断网重连后作业状态可核对，不重复启动 |
| 双向 TLS 与证书撤销 | 节点证书身份可验证，撤销后拒连 |
| 新旧版本短期共存 | 固定版本升级顺序下在途作业不丢 |
| 依赖与许可 | 上游发布的 Go 版本/依赖与交付链兼容，Apache-2.0 登记 CREDITS |

**no-go 备选**：自建轻量节点 agent，复用同一设备 CA、执行契约（启动许可、回执、游标补报）与 07 派发协议，仅替换传输层；产品语义与安全边界不变。选型结论与证据记录到 05。

## 脚本入口、依赖与文件

用户可粘贴脚本、上传文件、选择登记脚本，或指定已纳管主机上的脚本路径。一次性输入经鉴权保存为有摘要的制品；登记脚本还保存版本与参数 schema。审批卡展示实际内容、解释器、参数、执行位置、所需凭据用途和预期影响。一次批准只消费一次启动许可。只读脚本同样使用对应执行环境；平台内置结构化读写继续走 Tool Executor。平台内置诊断/验证模板是 Sandbox 的第二类载荷，登记与网络收敛规则见下文「平台内置诊断与验证模板（探针）」。

平台提供基础镜像并允许登记企业镜像。构建时预装 mysql、Python 驱动等依赖，按 OCI 摘要绑定批准；在非 root、只读根文件系统下验证实际入口。输入按授权清单物化到临时工作区，拒绝越界路径，输出以允许的路径、类型、大小和摘要登记。产物下载重新校验当前权限；敏感任务只交付批准的结构化结果。允许访问某个数据库还需要数据库账号本身具备恰当权限。

## 受管主机与执行端

**V5 纳管范围** 主机运维目标必须是已显式纳管的 Linux Kubernetes 节点。节点经 systemd+Receptor 主动出站 mTLS 连接平台，执行与授权复核通道不依赖 kubelet 或目标集群 API Server——这正是 kubelet 故障时仍可运维该节点的前提。非 k8s 纳管的独立 Linux 主机：数据模型（hosts 表）已预留登记能力，在满足主机→平台出站 mTLS 连通的前提下属后续按需扩展，V5 暂不提供。

v5 采用上游 Receptor 可执行程序作为远程作业后端，固定交付版本并保留上游许可。平台侧和节点侧使用同一程序的不同配置；交付依赖为 Receptor、平台适配器和节点执行程序。IssuePilot 的设备身份、执行快照和回执设计作为业务语义参考。[Receptor 上游项目](https://github.com/ansible/receptor)

| 环节 | 实施契约 |
|---|---|
| 平台提交 | 适配器以独立服务身份领取已批准的 execution，通过与 Receptor 共享的 Unix socket 提交固定工作类型。记录 execution ID、目标设备与 Receptor 工作单元标识。提交响应丢失时先核对，禁止盲目重投。 |
| 节点连接 | 显式纳管节点主动通过双向 TLS 连接平台 Receptor。将节点证书身份、Receptor 节点标识、平台 host ID 与适用的 Node UID 绑定；证书轮换与撤销进入设备审计。 |
| 本机执行 | 固定工作类型仅调用平台节点程序。该程序在启动前复核当前授权、目标和批准摘要，原子消费单次启动许可；授权服务不可达时暂停新执行。原始输出先在源头按策略处理，再交给 Receptor。 |
| 回报与恢复 | 优先复用上游工作单元状态、取消和结果查询。控制面保留业务执行事实；用本地启动回执弥补进程已启动但平台尚未收到结果的窗口。取消须核对进程实际终止，无法确认的副作用进入待核对。 |

首个集成用例使用真实节点上的已有脚本，分别注入批准后文件被替换、投递后启动前撤权、执行中断网重投、敏感输出四种情况。检查节点进程启动次数、回执、Receptor 两端作业目录与日志。另演练平台 Pod 重建后恢复工作单元查询，实测确定 Receptor 状态目录的持久卷和清理策略。上述证据作为放量条件。

节点 Receptor 由 Linux/systemd 管理，支持 kubelet 异常但主机网络仍可用时独立回报。管理员单独选择集群与节点范围，记录稳定 host ID、关联集群与 Node UID、设备身份、版本、心跳和吊销状态（存储见[数据模型](08-V5数据模型与迁移设计.md) hosts 表）。主机授权按角色、目标与动作决定。namespace 授权不能授予节点操作。由平台管理安装的场景，安装器仅接受固定版本的安装、升级、回滚、卸载动作；主机执行权限独立于普通平台组件。

### 设备身份与证书生命周期

设备信任链与内部服务 CA（见 07）分离，由平台设备 CA 承担：

1. **引导**：管理员在节点详情生成一次性登记令牌（有效期 15 分钟，绑定预登记的 host ID），经既有可信渠道交付节点。节点程序持令牌向平台换取设备证书，SAN 携带 host ID，换取时校验令牌未消费且 host 处于 pending。
2. **运行**：设备证书有效期 30 天，节点在半衰期经已建立的 mTLS 连接自动续期；续期时平台复核纳管状态与 Node UID，变化则拒绝续期并要求重新纳管。
3. **撤销**：平台维护吊销列表，适配器在提交前校验，Gateway/Receptor 两端周期性同步；吊销后停止派发并断开连接，进入设备审计。
4. **CA 轮换**：与内部 CA 同样采用双信任重叠期；设备 CA 私钥加密存于平台数据库，仅签发流程可读。

**授权复核通道**　节点程序启动前的授权与许可复核，经节点主动建立的反向 mTLS 连接向平台适配器发起，不依赖 kubelet 或目标集群 API Server——这正是 kubelet 故障时仍可回报的前提。节点与平台间网络分区时，新执行暂停、已批准任务展示离线待执行，这是预期行为并在节点详情与任务页明确呈现；分区期间不降级为本地自主授权。

**运行身份**　节点执行程序以 systemd 服务运行，按动作登记的 runAs 降权执行，默认专用低权账号；需要 root 的动作必须在动作策略中显式声明并在审批卡展示。不开放 sudo 白名单或任意提权；未定义运行身份的动作拒绝。

执行端用短期登记凭证建立设备身份，主动认证连接平台，轮换证书。启动前校验当前身份、Node UID、有效期、操作、参数、运行身份和一次性许可。已登记的只读诊断按明确的主机策略授权；维护变更、临时命令与脚本逐次真人批准。拒绝超出身份权限或未定义的动作。Node UID 或设备身份变化时重新纳管。

节点已有脚本先在获准读取范围内生成快照，展示内容并绑定摘要、解释器、参数和目标。获批后执行同一快照；依赖工作目录、相对文件或其他本机程序的脚本须明确声明，无法保持运行语义时停止。工作区脚本发往主机时同样校验制品摘要。主机本地临时目录用于清理，不提供 Sandbox 隔离保证。

节点维护命令可独立于脚本执行。按 execution ID 持久保存启动回执、进程状态、退出码与脱敏输出序号；连接恢复按游标补报。取消时终止对应进程并确认；失联显示待核对，禁止盲目重投。升级前排空，证书撤销后停止派发；离线卸载保持待清理，重连后核对。

## 从登记到执行结果

1. **登记。** 管理员登记脚本 ID、版本、内容摘要、参数 schema、固定摘要的运行镜像、允许访问的文件和网络、凭据引用。Skill 引用该 ID 和版本。登记时保存可审阅的内容，并在启动前按摘要取回和验证。
2. **提议与批准。** Runtime 提交 run ID、工具调用 ID 和请求参数。API 从已认证会话解析用户和目标，先鉴权，再向有资格的用户显示脚本内容、参数、目标和影响范围。审批绑定规范化参数、目标、脚本与镜像摘要、网络策略版本及凭据版本。输入或权限发生变化时，旧批准无法扩大执行范围。
3. **领取。** API 在一个数据库事务中持久化决定、执行状态和待投递事件。按工具调用 ID 去重。Executor 或 Runner 原子领取 execution ID，使用带期限的领取代次；API 拒绝旧代次提交的新状态。启动前再次校验用户、当前授权、目标和凭据。面向 Gateway 的短期租约独立于领取许可，可即时撤销。
4. **执行。** Runner 用 execution ID 派生唯一 Job 名并记录 Job UID；创建响应丢失时先查询同名对象、校验归属。对有副作用的任务关闭 Job 自动重试，启动器在运行用户代码前原子消费一次启动许可。用过的许可不能启动第二份脚本。执行账无法确定已发出的外部请求是否成功时进入“待核对”。
5. **展示。** Worker 提交有序、限长、脱敏的结果事件，API 按执行 ID 和序号去重。聊天、审批和审计关联同一执行 ID。SSE 断线从事件游标续传；任务详情独立展示退出状态、可公开输出和核对结论。模型总结失败不影响实际结果。

**执行状态与恢复边界**　与[控制面](02-Web平台服务拆分与运维控制面.md)的同名段落为同一契约（单一来源），本文不重复保存：待审批 → 已批准 → 已领取 → 执行中 → 成功／失败／待核对；取消先撤租约再终止；Secret 明文不进检查点、事件、队列与审计。

## Sandbox 的隔离与运维

首版使用原生 Kubernetes Job，复用超时、配额和结束后清理机制。Runner 只接受批准的模板字段，禁止用户直接提交 PodSpec。专用 namespace 强制非特权、非 root、只读根文件系统、禁止提权、宿主机挂载和运行时 socket。禁用默认 ServiceAccount token 自动挂载。工作目录按次分配，CPU、内存、临时存储和运行时间有上限。运行不受信脚本的节点应提供经过验证的隔离 RuntimeClass，例如 gVisor。运行时或网络隔离能力缺失时，平台显示脚本执行不可用。

**执行 namespace**：用户脚本固定落在**目标集群内**的专用 namespace，默认 `aegisops-sandbox`，由安装器创建并允许通过 `platform.sandbox.namespace` 覆盖；不按用户或执行再拆 namespace，隔离由每次 Job 的 securityContext、标签、NetworkPolicy、ResourceQuota 承担。该 namespace 的 Pod Security 采用 `restricted`；Runner 使用专用 ServiceAccount，Role 仅限该 namespace 内 `jobs`、`configmaps`、`pods`、`pods/log` 的 create/get/list/watch/delete，不授予集群级权限；清理按标签而非跨 namespace ownerReference。目标业务 namespace 的例外仅用于后续 `builtin-diagnostic` 只读探针，用户脚本不得使用。

### 判定边界与能力档位

Sandbox 的安全边界是**隔离、凭据作用域与网络出口**，不是命令白名单。判定对象是“一次 Job”（模板/镜像摘要、目标、网络目的地、凭据引用、运行身份、输出策略），沙箱内**不做 argv 只读证明、不设程序白名单、不适用 Pod exec 的只读租约**。业务 Pod exec 的三层证明与租约只服务“直接在业务容器内执行”的场景。

能力按载荷分级，不按命令逐条限制：

| 载荷 | 运行身份与能力 | 说明 |
|---|---|---|
| `builtin-diagnostic` | 允许 root 与 `NET_RAW` | 固定镜像摘要、60s 一次性 Job，`tcpdump`/`ping`/`iperf` 可用；仍受下文目的地与 NetworkPolicy 约束 |
| `user-script` | 非 root、无 capabilities、只读根 + 可写 `/tmp` | 允许任意命令，由隔离与网络策略兜底 |
| `credentialed` | 同 `user-script` | 额外注入短期凭据，输出按 `outputPolicy` 处理 |

### 凭据注入

- **登记**：`credentialRef {type, ref, key, scope}`，只存引用；审批绑定凭据版本与摘要，输入或权限变化时旧批准不扩大范围。
- **注入**：Runner 创建 Job 前解析短期值，写入 Job 环境变量或内存 tmpfs 文件（`/run/aegisops/creds/*`，0600，Job 级卷，不落盘）。绝不进入 argv、镜像、ConfigMap 或平台日志。
- **销毁**：Job 结束、取消或 TTL 到期即回收临时资产；后端凭据本身带短 TTL（数据库临时账号、Kubernetes `TokenRequest`、STS）。
- **审计**：只记录 `credentialRef`、版本、SHA-256 指纹与注入载体，不记录值。
- **输出策略**：无凭据任务默认原样输出，仅对注入值做精确脱敏；`outputPolicy=sensitive` 的任务默认只交付批准的结构化结果与退出码，原始 stdout/stderr 不落库、不进模型；放宽 `outputPolicy` 必须重新审批（诊断重跑）。

默认拒绝出站；允许访问 Gateway 和明确批准的外部目的地。**域名放行的落地选型**：NetworkPolicy 无法表达域名，首版用专用出站代理（Envoy 或等价物，按 SNI/HTTP Host 白名单放行）+ NetworkPolicy 只允许访问代理与 Gateway；具备 FQDN 能力的 CNI 可作为替代实现，但预检必须实测拒绝未登记域名后才接收脚本。仅向任务注入本次所需的短期凭据。普通任务默认原样输出并对注入值精确脱敏；`outputPolicy=sensitive` 的任务默认仅交付结构化结果与退出状态，原始 stdout/stderr 不进入聊天、持久化或 Kubernetes 容器日志。执行包装器在源头截获输出。

**失败排障路径**　敏感脚本原始明文永不落盘。执行失败且结构化结果不足以定位时，提供“诊断重跑”：生成新提议，显式放宽 outputPolicy（仍经精确值脱敏，不得改为 raw 明文），逐次真人批准后以同一冻结内容重跑。诊断重跑是新的 execution，同样消费一次性许可；不提供绕过审批的原始输出查看通道。

结束、取消或超时后撤销租约并回收临时资产；Runner 重启后按执行记录对账，清理孤立 Job。运维指标按执行类型观测排队时间、启动耗时、待核对数和清理积压。

### 平台内置诊断与验证模板（探针）

Sandbox 承载两类载荷：**用户脚本**（上文）与**平台内置诊断/验证模板**（本节）。后者是平台随二进制交付的只读诊断与功能验证工具集，不是用户可编辑脚本，也不接受用户提交 PodSpec。机制复用 HolmesGPT `run_preapproved_diagnostic_image`（Apache-2.0），执行后端为 V5 Sandbox Job，审批为服务端逐次真人审批；来源与复用范围见本文末尾清单与 `docs/CREDITS.md`。

**为什么需要**：功能与连通性验证所需的工具在业务容器里常缺失（精简镜像、distroless），而往业务 Pod 内安装工具或执行写入类测试会污染业务、改变被诊断对象。工具缺口由预批准诊断镜像补齐，不通过放宽业务容器内 exec 白名单解决：Pod exec 自动层只放行 `ps/top/df/ls/netstat/ss` 六类且排除 `cat` 与 `env`，其余按完整 argv 分类进入审批或硬拒。

**触发路径**：Agent 识别 `verify` 意图（功能验证、连通性验证、上传下载验证），且目标业务容器缺少所需工具或不宜承载该测试时，提议本模板。v4 阶段只做意图识别与边界话术（明确告知平台暂无法在业务容器内完成该验证，并给出可行的只读替代检查），不自建临时探针；本模板随 2.1 Sandbox 落地。

#### 机制规格

| 项 | 规格 |
|---|---|
| 入参与镜像 | `image / namespace / command / name`。image 按 **repository** 匹配白名单，服务端运行**固定 tag**：`nicolaka/netshoot:v0.13`、`busybox:1.37.0`、`curlimages/curl:8.11.1`，并绑定 OCI 摘要。模型不得提交 PodSpec |
| 服务端注入加固 | Runner 强制 `automountServiceAccountToken:false`、`allowPrivilegeEscalation:false`、内存 limit/requests、`hostNetwork/hostPID/hostIPC:false`，并打标签 `aegisops.io/diagnostic-pod:"true"`。这些字段不接受调用方覆盖 |
| 能力与运行身份 | 只读网络探测模板保留 capabilities 与 root、不设 CPU limit，以便 `tcpdump`/`ping`/`iperf` 可用，且必须配合隔离 RuntimeClass；带凭据或写入类模板按上文非 root、只读根文件系统基线 |
| 标识符校验 | 拒绝任何以 `-` 开头的 namespace/pod/container/name，防 flag 注入；作用于模板参数与 Job 名 |
| 目的地第一层：创建前校验 | 创建工作负载**之前**校验目标。云元数据与 link-local/loopback **无条件拒绝且不可配置**：`169.254.0.0/16`、`127.0.0.0/8`、`0.0.0.0/8`、`100.100.100.200`、`192.0.0.192`、`::1`、`fe80::/10`、`fd00:ec2::254`、`metadata.google.internal`；识别十进制/十六进制/八进制/短格式与 IPv4-mapped IPv6。集群外目标须本次审批显式登记才放行。**始终拒绝跟随重定向**（`curl -L`） |
| 目的地第二层：出站 NetworkPolicy | 按诊断 Pod 标签选择、`policyTypes:[Egress]`；DNS 规则必须带 `to:`（只写 ports 会把 53 端口变成任意外泄通道）；只放行 RFC1918 `ipBlock`，元数据与公网因未列入而被拒；Service CIDR 不在 RFC1918 时追加。与既有出站代理白名单**并存**，不互相替代 |
| 两层缺一不可 | 第一层看不到「只在 Pod 内解析到元数据地址的 DNS 名」（如 `169.254.169.254.nip.io`）与 `wget` 默认跟随重定向；第二层是 namespaced、在不执行 NetworkPolicy 的 CNI 上失效、且无法给模型可据以自纠的拒绝理由。预检必须实测「未登记域名被拒」与「元数据地址超时」后才接收该类执行 |
| 拒绝文案 | 点名被违反的规则与修正方式，返回结构化原因码 + 修正建议供模型自纠；按边界终态渲染，不报红（见 04 终态语义） |
| 授权 | 镜像白名单不是授权边界。仍逐用户校验集群/namespace/资源/动作，经 Gateway 与 Kubernetes RBAC；平台内置身份不放宽任何授权判断 |
| 审批 | 创建诊断工作负载本身是写操作，**服务端强制逐次真人审批**；不接受 `--skip-permissions`、批量批准与会话缓存 |
| 生命周期 | 一次性 Job，单次 60s 超时；`executionId/dispatchId` 绑定 Job UID、TTL 回收、孤立 Job 对账 |
| 并发与配额 | 服务端每会话/每集群并发上限 + 执行 namespace 的 `ResourceQuota`/`LimitRange`；配额拒绝返回可被模型理解的原因 |

#### 执行位置

- 探针 Job 落在**目标业务 namespace**（namespace 由调用方传入），仅受实际选中探针的策略约束，不自动取得业务 Pod 网络语义。出站 NetworkPolicy 须应用到每一个可能运行诊断的 namespace。
- **对上文「专用 namespace」规则的显式例外**：上文专用 namespace 约束适用于**用户脚本**；`payloadKind=builtin-diagnostic` 的只读探测模板允许落在目标业务 namespace，条件是——服务端注入的加固字段全部生效、镜像摘要绑定、目的地登记进 `specDigest`、一次性启动许可、TTL 回收、孤立 Job 对账、执行 namespace 已具备出站策略。**用户脚本不得使用该例外。**
- 与源无关的验证（服务是否应答、TLS 证书与握手、DNS 记录存在性）可在专用隔离 namespace 执行，结论限定为「目标服务自身行为」。

**网络语义等价**：同 namespace 只说明命名空间相同，**不继承目标 Pod 的 label 级 NetworkPolicy、mesh sidecar 身份与 ServiceAccount**（探针不复制目标 labels/SA）。因此结论分级表述：探针实测可达仅能直接证明探针自身视角；依赖 Pod label 选择器或 mesh mTLS 身份的可达性只能标注「待验证」并说明差异来源，优先用流观测 policy-verdict 回答。节点侧执行结果一律不得表述为业务 Pod 视角结论。

**为什么不能用主机执行替代**：Host Executor 在节点 host network namespace 执行——宿主 resolv.conf 与 search domain 不同于 kubelet 注入的 cluster DNS；多数 CNI 的 NetworkPolicy 不作用于 host namespace 流量；流量不经业务 sidecar；源 IP 为节点 IP 而非 Pod IP；出站 SNAT 路径不同。节点侧结论回答的是「节点能不能通」。授权边界同样不成立：namespace 授权不产生主机授权，为验证单 namespace 服务而授予节点执行权会把爆炸半径扩大到整节点及其他租户；且 2.2 前置 Receptor PoC 未完成，不可变宿主镜像（Bottlerocket/Flatcar/COS）自身也缺少诊断工具。

**按目标范围路由**：目标是节点自身或节点网络（kubelet、节点 DNS/resolved、节点→API Server 连通、CNI 组件、容器运行时、节点资源与内核参数、iptables、NodePort 监听、节点出口）→ Host Executor（2.2）。目标是业务 Pod 视角的功能与连通性 → 本模板。两者互补，不互相替代。

**复用同一执行契约，不新建生命周期**：登记 → 提议与批准 → 领取 → 执行 → 展示五步、`executionId/dispatchId` 绑定唯一 Job 与 Job UID、`specDigest` 冻结、一次性启动许可原子消费、领取代次、待核对、租约撤销与孤立 Job 对账，全部与用户脚本共用（见[控制面](./02-Web平台服务拆分与运维控制面.md)与[服务间契约](./07-V5服务间接口契约.md)）。

**模板登记**：复用 `scripts` / `script_versions`（见[数据模型](./08-V5数据模型与迁移设计.md)），不新增表结构：

- `runtime` JSON 增加 `payloadKind`：`user-script` | `builtin-diagnostic`，缺省 `user-script` 保持兼容。
- 内置模板行由平台迁移种子写入并绑定镜像 OCI 摘要；`parameter_schema` 为 `image`/`namespace`/`command`/`name` 加目标地址、端口、协议、超时、重试与判定阈值。
- 内置模板对用户不可编辑、不可停用；`script.manage` 不覆盖 `payloadKind=builtin-diagnostic` 的行。
- 审批卡展示：模板名与版本、镜像摘要、**本次目标清单**、参数、执行 namespace、所需凭据用途、预期影响与只读/写入定性。

**网络收敛**：默认拒绝出站不变。目的地在提议时显式登记，进审批卡与 `specDigest`，经出站代理白名单放行；未登记目的地一律拒绝，批准后不得替换或追加。第一层校验与第二层 NetworkPolicy 按上表同时生效。

**只读与写入定性**：连通性探测、TLS 握手、DNS 解析、只读 GET 属只读诊断；**上传、写入、提交类测试本质是写操作**，按写操作逐次真人审批，执行后必须回读目标状态验证，副作用进入任务核对结论。不得以「验证」名义把写操作降级为只读。

**凭据与输出**：探针默认不注入任何目标凭据，SA token 自动挂载关闭（探针不需要 API 访问）。需要读取 Kubernetes 资源时经 Gateway 逐用户校验授权。确需注入短期凭据的模板按 `outputPolicy` 输出：默认原样 + 精确脱敏，声明 `sensitive` 时只交付批准的结构化结果与退出状态，原始 stdout/stderr 不进聊天、持久化与容器日志；失败排障沿用上文「诊断重跑」，不提供绕过审批的原始输出通道。

**回收**：结束、取消或超时即撤销租约并回收 Job；TTL 到期强制回收；Runner 重启按执行记录对账清理孤立探针 Job。探针不得常驻，不引入预热池与容量调度。

**验收**：未登记目的地被拒；批准后目标替换被拒；元数据地址在各拼写下被拒且实测超时；`curl -L` 类重定向跟随被拒；以 `-` 开头的标识符被拒；投递后启动前撤权不启动；断网重连进入待核对而非重复启动；并发上限生效且 Quota 拒绝可被模型理解；Job 清理对账无泄漏；上传类测试按写审批并产生验证结论；业务容器缺工具时 v4 话术不假装已验证；label 级策略与 mesh 身份差异被标注为「待验证」；节点侧结果不得表述为业务 Pod 视角结论。

## 上游借鉴与复用清单

以以下提交为本次参考基线。两个仓库的根许可证均为 Apache-2.0。实施时优先提取已满足语义的最小代码、模板和测试夹具，保留原版权头、许可证及适用的 NOTICE，标明修改，在仓库 CREDITS 中登记提交、文件、用途和改动。下表区分可复制的实现片段与需要适配的产品策略。

| 来源与具体资产 | 采用方式与验收 |
|---|---|
| kagent [SandboxTemplate 类型](https://github.com/kagent-dev/kagent/blob/eb42f649/go/api/v1alpha3/sandboxtemplate_types.go) | 直接借鉴 workload.image 的 OCI digest 表达及上游校验正则，登记和审批共用。保留命名空间内策略引用语义。AegisOps 绑定批准时的策略版本，策略放宽需要重新批准。仅为一次性 Job 运行时无需安装整套 kagent CRD。 |
| kagent [Sandbox 生命周期端到端测试](https://github.com/kagent-dev/kagent/blob/eb42f649/go/core/test/e2e/sandbox_test.go) | 直接采用 lifecycle、expiration、template revision retention、controller restart 四类测试场景，适配为 Runner 重启、已批准旧版本校验和 Job 清理。上游 Substrate 与本项目 Job 后端不同，复用断言语义。 |
| HolmesGPT [Remediation Deployment](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/helm/holmes/templates/mcp-servers/kubernetes-remediation/deployment.yaml) 与 [对应 RBAC](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/helm/holmes/templates/mcp-servers/kubernetes-remediation/rbac.yaml) | 直接借鉴 Helm 中容器 securityContext、资源限制的适用片段，适配现有 Chart values。借鉴常规读与高权限工具分开启用的产品设计。Runner 的 Role 按实际 Job 生命周期收敛，目标业务集群访问继续逐用户校验。 |
| HolmesGPT [诊断镜像规格](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/specs/kubernetes-remediation-mcp.md) §3.1/§6.1–6.5、[目的地策略与出站 manifest](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/docs/data-sources/builtin-toolsets/kubernetes-remediation-mcp.md)、[values.yaml](https://github.com/HolmesGPT/holmesgpt/blob/0e55d511c/helm/holmes/values.yaml) | 复用 `run_preapproved_diagnostic_image` 的机制：固定 tag 镜像白名单（netshoot v0.13 / busybox 1.37.0 / curlimages-curl 8.11.1）、服务端注入加固字段与诊断 Pod 标签、标识符防 flag 注入、创建前目的地拒绝表（含全部 IP 拼写与元数据主机名）、按标签选择的 Egress NetworkPolicy（DNS 规则带 `to:`、只放行 RFC1918）、可自纠拒绝文案。manifest 与拒绝表在文档内联，可直接提取。MCP 服务端实现位于独立仓库 `robusta-dev/holmes-mcp-integrations`（#24、#39），本地参考基线只含规格、文档与 Helm 值，按规格重写 Go 版并登记来源。AegisOps 侧生效口径以上文探针小节为准：服务端逐次真人审批、Gateway/RBAC 授权、Job 后端、并发上限、等价性披露、能力与 root 按载荷分级。 |
| AegisOps [执行许可](../../../internal/executor/kubectl_proxy.go)、[Gateway](../../../internal/k8sgateway/gateway.go)、[SQL 事务](../../../internal/store/tx.go) | Web 后端复用命令分析、typed 操作、Gateway 请求校验和 store 事务。Web 平台新增跨进程执行许可和受认证的 Gateway 入口，服务发现、工作领取与访问租约由平台侧装配。 |

外部集成优先使用现成 MCP 服务。内部固定工具继续由现有 Go 服务提供，免去重新实现工具协议的工作。上游通用运维服务持有的权限不能替代 AegisOps 的 namespace 授权、Pod exec 完整 argv 分类与一次性许可和 Secret 专用通道。


## 交付与验收

先上线无凭据文件处理，再验证带 mysql 客户端镜像的只读数据库脚本、出站拒绝和凭据撤销；用隔离测试库核验权限与输出。节点执行按登记与吊销、只读诊断、逐次批准的维护操作、脚本快照四步推进。用单个测试节点验证内容替换、重复派发、断线补报、取消、升级回滚、卸载。最后演练总纲中的跨集群与主机维护任务，并保留部分失败证据。

借鉴 IssuePilot 的设备身份、宿主进程回执和冻结制品流程，适配 AegisOps 独立部署及逐目标授权。AWS Systems Manager 的受管主机和 Run Command 可作为远程操作语义参考。[AWS Run Command](https://docs.aws.amazon.com/systems-manager/latest/userguide/run-command.html)

## 2.1 交付次序与业务验收

先验证隔离、实际出站与清理，再交付受控内置诊断及登记脚本，最后扩展带依赖载荷。探针仅在显式启用且隔离验收通过的范围开放。镜像执行按审批绑定的 digest 拉取，tag 仅作登记与展示。写入型模板走专用隔离 namespace，不适用业务 namespace 只读例外。

以“应用连不上数据库，容器缺工具”为验收。被动证据不足后申请指定目的地探测。构造同 namespace 下探针成功而业务 Pod 被不同策略限制的对照，必须显示“探针可达，业务 Pod 待验证”。[Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/) 的允许范围可叠加，不能仅凭已创建限制策略判定隔离有效。预检现有选择器、其他放行规则、CNI 执行能力与实际拒绝效果；无法证明出站边界时停止调度。另验未授权、目标替换、重定向、取消与孤立 Job 回收。
