package tools

import "strings"

// ToolsetInstructions 是一组工具的数据驱动使用指令（V4 P2 §3.5）。
// 结构借鉴 HolmesGPT _toolsets_instructions.jinja2：每个启用的 toolset 注入
// `## name` + llm_instructions；新增场景只改数据表，不改提示词代码。
type ToolsetInstructions struct {
	Name         string
	Tools        []string
	Instructions string
}

// toolsetCatalog 是内置工具集指令数据表。条目内容借鉴 HolmesGPT 对应 toolset 的
// llm_instructions（kubernetes/logs、kubernetes/core top 快照语义、cilium 被动
// 观测优先顺序已落入内置连通性 Skill 正文），并按 AegisOps 工具名与安全口径适配。
var toolsetCatalog = []ToolsetInstructions{
	{
		Name:  "kubernetes/inspect",
		Tools: []string{"get_resource", "list_resources", "diagnose_resource", "get_events", "get_node_usage", "get_secret_info"},
		Instructions: `get_resource 查看已知对象，list_resources 发现资源与续页，diagnose_resource 聚合已知故障对象的诊断，get_events 优先按对象 UID 过滤，get_node_usage 读取采样用量。
top/用量类数据是当前快照，不是时间序列指标；不要用它生成历史趋势图。
Secret 元数据使用 get_secret_info；敏感读取使用独立、逐次确认的 get_secret_value。`,
	},
	{
		Name:  "kubernetes/logs",
		Tools: []string{"get_logs"},
		Instructions: `始终告诉用户取了什么日志、怎么取的：覆盖的时间窗口（即使是默认值）、行数限制与实际展示条数、使用的过滤条件。
Pod 启动失败或崩溃时，同时查看 current 与 previous 日志并把它们当作同一条日志流——重启后只看 current 可能错过关键信息。
多容器 Pod 要为所有相关容器取日志。`,
	},
	{
		Name:  "kubernetes/scan",
		Tools: []string{"scan_cluster"},
		Instructions: `命名空间级/局部批量健康（这个 ns 有没有异常/这批服务正不正常）首选 scan_cluster namespace=<ns>：规则引擎一次性覆盖全部规则，秒级返回 Findings、故障链聚合与健康评分；不要逐个枚举 Pod 代替规则体检。细节再按需 kubectl -o yaml 深挖单个对象。
集群全景（检查集群健康/集群状态）用 scan_cluster() 全量，并结合以下维度：节点状态、资源压力、命名空间与异常 Pod、系统组件、Warning Events、近期变化。根据初步证据选择最有价值的维度，不必为“完整”调用无关工具。
输出结构：整体状态 → 关键异常 → 关键证据 → 健康评分与整体评估 → 建议。给出两个评分：规则健康评分（scan_cluster 程序计算，0-100）与你的综合健康评分（0-100），并解释两者差异；评分偏低时列出主要扣分项，不要只报一个数字。
metrics-server 不可用时直接说明，不要臆造资源使用数据。`,
	},
	{
		Name:  "kubernetes/exec",
		Tools: []string{"exec_pod"},
		Instructions: `容器目录、属性、磁盘、进程和连接状态优先使用 exec_pod；明确 namespace、Pod 与多容器目标，遵守「容器执行边界」的三层分类。`,
	},
	{
		Name:  "kubernetes/kubectl",
		Tools: []string{"kubectl"},
		Instructions: `结构化工具返回摘要。需要未覆盖字段、原始证据或长尾资源时，用 kubectl 查询对应字段（-o yaml）。CRD 或自定义资源（非内置 Kind）直接用 kubectl get <kind> <name> -n <ns> -o yaml。
kubectl 只读命令（get/describe/list/logs/events/top/explain/api-resources/version、rollout history/status）自动执行。可证明只读的组合也自动执行：管道每一段都是 kubectl 只读查询或受支持的过滤器（grep/head/tail/sort/uniq/wc/cut/tr/jq），以及用 && / || / ; 连接的多条只读查询，例如 kubectl get po -A | grep mysql、kubectl get pods -n team -o json | jq -r '.items[].metadata.name'。
组合里不要使用 awk/sed/xargs/tee/解释器/curl、重定向 >、命令替换 $()、变量、通配符或未知参数：这些会整体升级为人工审批。过滤器只处理管道输入，不能带文件参数（grep 只能有一个模式参数，jq 只能有一个字面量表达式）。
已有资源的写命令（patch/scale/delete/rollout/apply 等，含 JSON patch 与复合 shell 构造）统一用 kubectl 生成完整命令，均触发人工审批；管道里只要出现第二条写命令，整条组合进入审批。资源创建不走 kubectl，统一使用 create_resource。`,
	},
	{
		Name:  "kubernetes/create",
		Tools: []string{"create_resource"},
		Instructions: `资源创建统一使用 create_resource：dry_run → 提案 → 确认 → apply，遵守「创建行为约束」。创建相关只读取证（namespace、StorageClass、同名资源、节点容量等）自动执行，不触发审批。`,
	},
	{
		Name:  "skills",
		Tools: []string{"list_skills", "fetch_skill"},
		Instructions: `Skill 目录是本轮可用 Skill 的权威清单；fetch_skill 按名称取回正文，仅在明确匹配当前场景时取回。list_skills 回答“有哪些 skill/某 skill 干什么”类咨询。`,
	},
}

// RenderToolsetInstructions 只渲染当前可见工具所属的 toolset 指令；
// 工具全部不可见（被禁用/失败）的 toolset 不注入，其不可用原因由
// RenderUnavailableCatalog 单独披露。
func RenderToolsetInstructions(visible map[string]bool) string {
	var sb strings.Builder
	for _, ts := range toolsetCatalog {
		hit := false
		for _, name := range ts.Tools {
			if visible[name] {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("\n\n## 工具集使用指令")
		}
		sb.WriteString("\n### " + ts.Name + "\n" + ts.Instructions + "\n")
	}
	return sb.String()
}