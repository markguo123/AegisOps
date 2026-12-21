package agent

import (
	"fmt"
	"strings"
)

// 能力清单只从显式公开表生成（V4.1.0 步骤 2）：
//   - Hidden 项即使已启用也不进入提示词、不参与回答口径，避免通过模型侧
//     泄露部署方不打算公开的模块名或开关状态；
//   - 未启用项必须显式说“未启用”，不能靠模型猜测，也不能出现“可以执行”
//     与配置不一致的承诺；
//   - 通用对话只列出与集群无关的能力，任何集群能力都标注为需要在集群对话
//     中使用。
const (
	CapabilityModel           = "model"
	CapabilityGeneralDialog   = "general_dialog"
	CapabilityClusterRead     = "cluster_read"
	CapabilityInspection      = "inspection"
	CapabilityCreate          = "create"
	CapabilityExecPod         = "exec_pod"
	CapabilitySecretRead      = "secret_read"
	CapabilitySecretCreate    = "secret_create"
	CapabilitySkills          = "skills"
	CapabilityApproval        = "approval"
	CapabilityMCPClient       = "mcp_client"
	CapabilityPlatformShell   = "platform_shell"
	CapabilitySecretPlaintext = "secret_plaintext_reveal"
)

// ProductCapability 是产品能力表的一行。Enabled/Applicable 由本轮的
// CapabilityFacts 计算，Hidden 是发布口径而不是运行时状态。
type ProductCapability struct {
	ID       string
	Title    string
	Detail   string
	Disabled string
	// Applicable 表示该能力属于当前对话模式的能力集合；不适用时整行不出现。
	Applicable bool
	Enabled    bool
	// Hidden 恒为发布口径：为 true 时任何模式下都不渲染。
	Hidden bool
}

// CapabilityFacts 是本轮真实生效的产品能力事实，由 service 层从生效配置
// 组装，Agent 只负责按公开口径渲染。
type CapabilityFacts struct {
	inspectionUnavailable bool
	readUnavailable       bool
	Mode                  string // general | cluster
	ModelEnabled          bool
	CreateEnabled         bool
	ExecPodEnabled        bool
	SecretReadEnabled     bool
	SecretCreateEnabled   bool
	MCPEnabled            bool
	SkillCount            int
	ApprovalRequired      bool
}

// IsGeneral 表示通用对话模式。
func (f CapabilityFacts) IsGeneral() bool { return f.Mode == "general" }

// capabilities 生成完整能力表（含 Hidden 项与不适用项），供渲染与测试共用。
func (f CapabilityFacts) capabilities() []ProductCapability {
	general := f.IsGeneral()
	cluster := !general
	return []ProductCapability{
		{
			ID:         CapabilityGeneralDialog,
			Title:      "通用对话",
			Detail:     "技术咨询、用户提供的日志/YAML/配置分析与文档草稿；不连接集群，也不执行任何操作",
			Applicable: general,
			Enabled:    true,
		},
		{
			ID:         CapabilityModel,
			Title:      "模型生成",
			Detail:     "已连接模型服务，回答由模型生成并标注推断与待确认项",
			Disabled:   "模型服务未启用，只能给出静态说明，不能生成分析或草稿",
			Applicable: true,
			Enabled:    f.ModelEnabled,
		},
		{
			ID:         CapabilityClusterRead,
			Title:      "集群读取与故障诊断",
			Detail:     "仅在已授权集群/namespace 内只读取证，结论区分实测证据与推断",
			Applicable: cluster,
			Enabled:    !f.readUnavailable,
		},
		{
			ID:         CapabilityInspection,
			Title:      "集群巡检",
			Detail:     "按规则与证据生成巡检报告；规则命中不等于故障确认",
			Applicable: cluster,
			Enabled:    !f.inspectionUnavailable,
		},
		{
			ID:         CapabilityCreate,
			Title:      "结构化资源创建",
			Detail:     "生成清单草稿，经真人审批后执行并回读验证；生成草稿本身不产生执行资格",
			Disabled:   "本轮无法使用结构化创建工具。可编写清单草稿。扩缩容、重启等其他变更按各自工具与授权独立判断",
			Applicable: cluster,
			Enabled:    f.CreateEnabled,
		},
		{
			ID:         CapabilityExecPod,
			Title:      "容器内只读诊断",
			Detail:     "按三层策略执行：可证明只读自动执行，无法证明的逐次真人审批，写入/解释器/脚本硬拒绝",
			Disabled:   "本轮无法使用容器诊断工具，可按权限查看日志和资源状态",
			Applicable: cluster,
			Enabled:    f.ExecPodEnabled,
		},
		{
			ID:         CapabilitySecretRead,
			Title:      "Secret 按需诊断读取",
			Detail:     "按具体 Secret/key 逐次征得用户同意；明文只进入当前轮模型请求，其他出口保持脱敏",
			Disabled:   "Secret 按需读取未启用，只能查看 Secret 元数据",
			Applicable: cluster,
			Enabled:    f.SecretReadEnabled,
		},
		{
			ID:         CapabilitySecretCreate,
			Title:      "Secret 创建",
			Detail:     "值不进入模型上下文，创建后只回读元数据",
			Disabled:   "Secret 创建未启用",
			Applicable: cluster,
			Enabled:    f.SecretCreateEnabled,
		},
		{
			ID:         CapabilitySkills,
			Title:      "产品排查技能",
			Detail:     fmt.Sprintf("版本内置 %d 篇排查方法，按问题匹配后按需加载正文，只注入不执行", f.SkillCount),
			Disabled:   "当前没有可用的产品排查技能",
			Applicable: cluster,
			Enabled:    f.SkillCount > 0,
		},
		{
			ID:         CapabilityApproval,
			Title:      "真人审批",
			Detail:     "写操作与无法证明只读的命令必须由真人逐次审批，审批不构成权限授予",
			Disabled:   "当前配置不需要审批，因为没有可执行的写操作",
			Applicable: cluster,
			Enabled:    f.ApprovalRequired,
		},
		{
			ID:     CapabilityMCPClient,
			Title:  "外部 MCP 工具",
			Detail: "MCP 客户端接入的外部工具",
			Hidden: true,
			// MCP 是部署方可选隐藏模块：无论开关如何都不进入公开能力口径。
			Applicable: false,
			Enabled:    f.MCPEnabled,
		},
		{
			ID:      CapabilityPlatformShell,
			Title:   "平台容器 kubectl Shell",
			Detail:  "平台服务容器内的交互式 kubectl shell",
			Hidden:  true,
			Enabled: true,
		},
		{
			ID:      CapabilitySecretPlaintext,
			Title:   "Secret 明文回显",
			Detail:  "授权用户在独立接口按需查看明文",
			Hidden:  true,
			Enabled: f.SecretReadEnabled,
		},
	}
}

// PublicCapabilities 返回可公开渲染的能力行：过滤 Hidden 与不适用项。
func (f CapabilityFacts) PublicCapabilities() []ProductCapability {
	all := f.capabilities()
	out := make([]ProductCapability, 0, len(all))
	for _, c := range all {
		if c.Hidden || !c.Applicable {
			continue
		}
		out = append(out, c)
	}
	return out
}

// HiddenCapabilityIDs 返回 Hidden 项 ID，供测试断言这些名字不会出现在提示词。
func HiddenCapabilityIDs() []string {
	facts := CapabilityFacts{Mode: "cluster", ModelEnabled: true, CreateEnabled: true, ExecPodEnabled: true, SecretReadEnabled: true, SecretCreateEnabled: true, MCPEnabled: true, SkillCount: 6, ApprovalRequired: true}
	var ids []string
	for _, c := range facts.capabilities() {
		if c.Hidden {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// RenderCapabilityFacts 把本轮生效能力渲染成系统提示词段落。
// 未启用项显式列出，避免模块关闭后模型仍按“产品支持”回答。
func RenderCapabilityFacts(f CapabilityFacts) string {
	rows := f.PublicCapabilities()
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## 本轮生效的产品能力\n")
	b.WriteString("技术咨询和脚本、清单草稿始终可以提供。草稿须标明未执行。实际操作以本轮可见工具为限，具体目标须实时核权并遵守审批要求。\n")
	for _, c := range rows {
		if c.Enabled {
			fmt.Fprintf(&b, "- %s：%s\n", c.Title, c.Detail)
			continue
		}
		detail := c.Disabled
		if detail == "" {
			detail = "当前配置未启用"
		}
		fmt.Fprintf(&b, "- %s：未启用。%s\n", c.Title, detail)
	}
	b.WriteString("清单仅概述产品能力。未列出的操作依照本轮工具判断，未知状态标为待确认。缺少工具时可解释手工步骤，禁止声称已执行。")
	return b.String()
}
