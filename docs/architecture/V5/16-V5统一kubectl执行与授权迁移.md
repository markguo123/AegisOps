# V5 统一 kubectl 执行与授权迁移

**已决定，待实施。** 适用于 V5 的 1.5 S1 及后续阶段。涉及业务 Pod 执行的旧三层判定、专用权限、预检和租约要求全部退出 V5 验收。05、07、08、10、11 的历史记录只说明当时实现。V4 维护线不变。

## 1. 产品行为

**默认开放工具入口，沿用平台操作权限。** 所有已接入集群默认支持原生 kubectl 表达，无全局、集群、角色、用户或会话级容器诊断开关。模型按任务自行选择，不先询问是否启用 exec。工具可见性遵循现有 kubectl 能力过滤，展示不产生授权。

| 实际目标上的有效权限 | 模型需要进容器时的行为 |
|---|---|
| 仅查看、日志、报告或无目标权限 | 不执行，不发操作审批。可继续用已授权的日志、事件等取证。需要提权时只申请现有“创建与运维” |
| 已有创建与运维，且目标和 RBAC 检查通过 | 直接提交本次 kubectl 操作审批，批准后执行一次。无需申请第二项权限 |
| 管理员 | 沿用平台管理员范围，同样检查集群 RBAC 和逐次操作审批 |
| 已撤权、目标隔离失败或集群拒绝 | 直接返回边界，禁止同义重试或经其他工具绕行 |

同一命令可以是诊断，也可以修改容器状态。取消命令内容分类后，按模型声称的“诊断”放行会让只读权限实际具备执行能力。因此所有 pods/exec 均归入平台可能写入的操作。

模型需要在业务容器里执行命令时，直接调用已有 kubectl 工具，例如 `kubectl exec -n orders api-0 -c app -- df -h`。用户无需先申请“容器内诊断”。工具清单、提示词、Skill、能力摘要、审批卡和重试提示统一使用 kubectl。CLI、Web、任务、脚本和外部接入共享平台授权与执行边界。无需为了这一项引入 Sandbox 或新的通用工具。

借鉴 IssuePilot 原生 kubectl + Gateway 的做法。**取消所有容器内命令分级，包括只读自动执行。** 只要请求是 pods/exec，统一按可能写入走现有 operate 范围和逐次真人审批。即使 df 也需批准。无独立 exec、exec_operate、shell 附加权限或开关，无二次 exec 审批、人工只读租约、白名单、SQL 解析或 readlink 探针。审批不可被批量、缓存、自动化或 skip-permissions 代替。已有一次有效的精确批准直接复用一次，不重复弹卡。

本轮覆盖 Agent 非交互命令。既有交互终端、attach、端口转发等产品范围不变。平台本地 Bash、Sandbox 作业和主机操作保留各自规则。容器内解释器或脚本作为远端参数传递，平台不拼接 shell。外层 kubectl 的目标、身份覆盖、重定向和本地解释器限制继续生效。

## 2. 单条执行的契约

1. 工具层只解析 kubectl 外层语法。按 kubectl 语义分离远端 argv，保留顺序、空串、重复参数与引号解析后的值。远端的 -n、--server 等不得被当成连接参数。禁止用户替换凭据或目标。解析默认容器、工作负载选择等时先确定唯一实际 Pod 和容器，批准后不能重新选 Pod。无法确定则要求补全。
2. 同一身份核对集群、namespace、资源范围、目标 Pod 读取与实际 pods/exec 动词的 Kubernetes RBAC，复用现有目标隔离检查。无权不发审批。平台 Authorizer 按真实子资源映射 operate，禁止把 GET 升级当 read。SSAR、真实请求、审批和执行共用映射。普通 Pod GET 与 logs 不变。
3. 使用原 kubectl ExecutionSpec、审批与执行账。卡片披露集群、namespace、实际 Pod/UID、容器/实例、完整远端参数（敏感值脱敏）、隔离结果及可能写入、读取容器凭据和影响业务的风险。绑定来源、主体、目标、协议选项及有序 argv 摘要至 specDigest。不得只批准一个外层脚本就允许任意后续流。无法事先确定请求的调用须在实际请求处取得对应批准，否则不派发。
4. Gateway 在普通集群前缀下识别原生 `/api/v1/namespaces/{ns}/pods/{pod}/exec`，复用升级处理器。对支持的 GET WebSocket / POST SPDY 按实际集群核验 get/create。启用 [AuthorizePodWebsocketUpgradeCreatePermission](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/) 时 GET 还需 create，覆盖仅 get 被拒的回归。统一登记可能写入的派发。仅合法流式请求升级，其他 CRUD 继续拒绝任意 Upgrade。重建可信上游请求，拒绝歧义编码、重复单值参数及未绑定选项。最终同步复核授权、凭据版本、UID、containerId、摘要及到期时间。目标变化使批准失效。使用现有 permit、targetLeaseRef 和 dispatch CAS，不另签 exec 准备许可。
5. 上游拨号前持久登记一次。协议回退、连接重建、响应丢失和跨副本竞争不得产生第二次执行。登记后结果不明进入核对，不能因 101 或断流判成功。撤权或超时关闭流并记录实际关闭结果，不能据此声称远端进程已停止。保留输出限额、脱敏、退出码、失败审计和写后验证。缺工具明确告知，可建议 03 的诊断模板。

**授权含义必须展示给管理员和审批人。** operate 包含申请在容器内执行任意命令的能力。容器进程可能接触挂载凭据、修改文件或访问其他服务，Kubernetes RBAC 无法逐条约束容器内的行为。保留平台已识别的 Secret 专用同意、destroy、主机隔离和拒绝后禁止改道规则。不能承诺任意命令下的内容隔离或完全脱敏。若目标要求禁止这类接触，应在目标身份、挂载、网络及 Kubernetes RBAC 层隔离，不依赖命令分类。

## 3. 1.5 S1 存量处置与交付顺序

| 顺序 | 改造面 | 完成条件 |
|---|---|---|
| S1-1 | internal/authz、store、权限 API、Web | 按第 4 节统一 operate，先完成升级预检。新旧节点不能混用两套权限语义 |
| S1-2 | internal/tools、cmdplan、executor、executionworker/podexec.go、executioncontrol、controlapi | 取消 exec_pod 和 prepare_pod_exec 的注册、claim、review、签发、专用执行器与证明。现有 podExecSpec 中的目标字段移入 kubectl 约束，保留 ArgvDigest 和共用许可。按真实调用关系清除专用配置、指标和测试，不删除通用解析与执行账 |
| S1-3 | gatewayresolver/exec.go、k8sgateway/exec_proxy.go、gatewayplane | 复用 PodInstanceReader、凭据校验、UpgradeAwareHandler、StreamRegistry、撤权广播、permit/dispatch 防重和既有代理测试。旧省略 /api/v1 的专用 URL 退役，不重定向。协议处理可独立成文件，不形成第二个产品入口 |
| S1-4 | 全链路 | 用真实 kubectl 客户端打通审批、Worker、Gateway 与模拟上游。未贯通前不可回退直连或放开通用 Upgrade。保留扫描、恢复核对、身份、通知等并行验收项 |
| S2/S3 | 全部生产入口和部署 | 清理旧 inline 路径、模板、环境变量、帮助与默认值，验证多副本和实际客户端版本。后续合并 main 不复活旧工具 |

## 4. 授权和升级

operate 是授权界面的“创建与运维”，按集群和命名空间等范围授予，不是全局角色。例如只在 orders 获得创建与运维的人可以在那里提交容器命令审批，不能据此进入其他命名空间。仅有诊断读取权限不够。

- 删除 ActionExec、RequestExec 的活动语义及 exec requires operate 校验。覆盖有效权限、资源 profile、管理员、角色、集群委派、授权覆盖比较、批量导入、权限目录、申请草稿、续期、审核、通知和 Web 用户编辑。前端 web/src/api/access.ts 与服务端 internal/store/access_requests.go 同步移除 exec 枚举和隐式补 operate。新写入含旧枚举明确报错，不能静默转换。operate 文案明确包含经审批的容器命令。HostActionExecute 与平台 shell 不改。
- 生产升级直接使用新语义。已有 operate 的用户可在其原授权范围内发起容器命令审批。管理员在升级后按需手动补授 operate。系统不自动扩授、不设置额外的升级确认门槛。
- 停止旧派发并排空或关闭活动流，未明结果进入核对。有效授权读取时忽略旧 exec，保存编辑时不再提交该动作。保留原有其他动作、期限和范围。仅有 exec 的记录不产生有效操作权限，系统不补 operate。涉及旧语义的未决申请、待执行批准、旧租约和排队任务作废并提示重新提交。刷新授权版本和缓存。历史审批、会话和审计只读保留原值，禁止重放。迁移可重跑，SQLite/MySQL 同验，不改已发布迁移。回滚需停派发、核对在途执行并恢复配套权限快照，不能只回滚二进制。

## 5. 验收门槛

- 普通 get/logs 不回归。仅 read、跨 namespace、过期、撤权或 RBAC 不足均零上游 exec、零审批。operate 同范围下 df、未知程序、远端脚本和写命令走相同流程，每次一张卡，批准一次最多一次派发，拒绝零派发。无预检 exec。
- 真实参数边界、目标替换、容器重启、审批篡改、旧 URL、非目标 Upgrade、拒绝改道、敏感输出、非零退出、断流、回退重放和双副本竞争均有负例。测试用模拟目标或隔离验收环境。记录协议、客户端和服务端版本。
- 覆盖旧 operate、exec 单项、组合、过期、委派、历史展示、重复迁移与旧客户端写入。检查用户配置、目录、申请、审核及模型可见工具均无独立 exec。全量 Go test/vet、前端测试/类型检查/构建、双库及真实隔离环境结果分别登记，未验不记完成。
