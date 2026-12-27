package agent

import (
	"strings"
	"testing"
)

// TestPublicCapabilitiesHideDeploymentModules 锁住发布口径：隐藏模块既不进入
// 公开能力表，也不出现在渲染后的提示词里（含模块名与开关状态）。
func TestPublicCapabilitiesHideDeploymentModules(t *testing.T) {
	facts := CapabilityFacts{
		Mode: "cluster", ModelEnabled: true, CreateEnabled: true, ExecPodEnabled: true,
		SecretReadEnabled: true, SecretCreateEnabled: true, MCPEnabled: true,
		SkillCount: 6, ApprovalRequired: true,
	}
	hidden := map[string]bool{}
	for _, id := range HiddenCapabilityIDs() {
		hidden[id] = true
	}
	if len(hidden) == 0 {
		t.Fatal("公开表必须至少有一个隐藏项用于验证口径")
	}
	for _, row := range facts.PublicCapabilities() {
		if hidden[row.ID] {
			t.Fatalf("隐藏能力进入了公开表: %s", row.ID)
		}
	}
	text := RenderCapabilityFacts(facts)
	for _, id := range HiddenCapabilityIDs() {
		if strings.Contains(text, id) {
			t.Fatalf("隐藏能力 ID 出现在提示词中: %s", id)
		}
	}
	for _, leak := range []string{"外部 MCP 工具", "平台容器 kubectl Shell", "Secret 明文回显"} {
		if strings.Contains(text, leak) {
			t.Fatalf("隐藏模块标题出现在提示词中: %s", leak)
		}
	}
}

// TestCapabilityFactsRenderDisabledModules 锁住“模块关闭时回答与配置一致”：
// 关闭的模块必须显式渲染为未启用，而不是从清单里静默消失。
func TestCapabilityFactsRenderDisabledModules(t *testing.T) {
	facts := CapabilityFacts{Mode: "cluster", ModelEnabled: true, ApprovalRequired: true}
	text := RenderCapabilityFacts(facts)
	for _, want := range []string{
		"## 本轮生效的产品能力",
		"结构化资源创建：未启用。",
		"本轮无法使用容器诊断工具",
		"Secret 按需读取未启用",
		"Secret 创建未启用",
		"当前没有可用的产品排查技能",
		"技术咨询和脚本、清单草稿始终可以提供",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("提示词缺少未启用口径 %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\n- 集群读取与故障诊断：未启用") {
		t.Fatal("只读诊断能力不应因配置被渲染为未启用")
	}
}

// TestGeneralCapabilitiesExcludeClusterRows 锁住模式隔离：通用对话的能力表
// 不含任何集群能力行，避免模型把集群操作步骤当成本轮可用能力。
func TestGeneralCapabilitiesExcludeClusterRows(t *testing.T) {
	facts := CapabilityFacts{Mode: "general", ModelEnabled: true}
	rows := facts.PublicCapabilities()
	if len(rows) != 2 {
		t.Fatalf("通用对话公开能力行数 = %d, want 2", len(rows))
	}
	for _, row := range rows {
		if row.ID != CapabilityGeneralDialog && row.ID != CapabilityModel {
			t.Fatalf("通用对话出现了集群能力: %s", row.ID)
		}
	}
	text := RenderCapabilityFacts(facts)
	if strings.Contains(text, "集群巡检") || strings.Contains(text, "容器命令执行") {
		t.Fatalf("通用对话渲染了集群能力:\n%s", text)
	}
}

// TestRenderedCapabilitiesFollowFacts 锁住启用项按事实渲染，未启用项不得出现
// “可执行/已启用”式承诺。
func TestRenderedCapabilitiesFollowFacts(t *testing.T) {
	off := RenderCapabilityFacts(CapabilityFacts{Mode: "cluster", ModelEnabled: true})
	if strings.Contains(off, "经真人审批后执行并回读验证") {
		t.Fatal("create 未启用时不应渲染执行承诺")
	}
	on := RenderCapabilityFacts(CapabilityFacts{
		Mode: "cluster", ModelEnabled: true, CreateEnabled: true, ExecPodEnabled: true,
		SecretReadEnabled: true, SecretCreateEnabled: true, SkillCount: 6, ApprovalRequired: true,
	})
	for _, want := range []string{
		"结构化资源创建：生成清单草稿",
		"容器命令执行：需要目标范围的 operate 权限",
		"Secret 按需诊断读取：按具体 Secret/key 逐次征得用户同意",
		"产品排查技能：版本内置 6 篇排查方法",
		"真人审批：写操作与无法证明只读的命令必须由真人逐次审批",
	} {
		if !strings.Contains(on, want) {
			t.Fatalf("启用能力渲染缺少 %q:\n%s", want, on)
		}
	}
}
