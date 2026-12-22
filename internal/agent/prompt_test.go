package agent

import (
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestBasePromptIncludesR6CreateProtocol(t *testing.T) {
	p := basePrompt()
	required := []string{
		"创建行为约束",
		"create_resource",
		"mode=dry_run",
		"proposal_id",
		"mode=apply",
		"required_inputs",
		"禁止编造默认值",
		"$GENERATE",
		"$ASK",
		"被拒绝 2 次",
		"kubectl create secret",
	}
	for _, want := range required {
		if !strings.Contains(p, want) {
			t.Errorf("basePrompt missing %q", want)
		}
	}
}

func TestBasePromptUsesAegisOpsIdentity(t *testing.T) {
	p := basePrompt()
	for _, want := range []string{
		"你是 AegisOps（云原生 AI 助手与智能运维平台）",
		"AegisOps，你的云原生 AI 助手",
		"必须自称 AegisOps",
		"不得自称 k8s-ai",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("basePrompt 缺少产品身份约束 %q", want)
		}
	}
}

func TestBasePromptRoutesCreateIntentAwayFromKubectl(t *testing.T) {
	p := basePrompt()
	for _, want := range []string{
		"创建/部署/新建意图",
		"不要把资源创建改写成 kubectl create/apply",
		"资源创建统一使用 **create_resource**",
		"不走 kubectl create/apply",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("basePrompt 缺少创建意图路由约束 %q", want)
		}
	}
}

func TestBasePromptOrdersDryRunBeforeApply(t *testing.T) {
	p := basePrompt()
	i := strings.Index(p, "先调 **create_resource(mode=dry_run")
	j := strings.Index(p, "再调 **create_resource(mode=apply")
	if i == -1 || j == -1 || i >= j {
		t.Fatalf("basePrompt 未按 dry_run → 提案 → apply 顺序描述创建流程 (i=%d j=%d)", i, j)
	}
}

func TestShimPromptIncludesCreateProtocol(t *testing.T) {
	p := shimPrompt("[]", "create_resource")
	for _, want := range []string{
		"创建行为约束",
		"create_resource",
		"mode=dry_run",
		"mode=apply",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("shimPrompt missing %q", want)
		}
	}
}

func TestClarificationRuleAppliesToNativeAndShimPrompts(t *testing.T) {
	for _, prompt := range []string{basePrompt(), shimPrompt("[]", "")} {
		for _, clause := range []string{
			"适用于所有任务",
			"在当前授权范围内只读核实候选",
			"能可靠确定任务意图、目标、范围及必要参数时，直接推进",
			"只有剩余歧义会实质改变操作、目标、范围、结果或风险时，才用 ask_user_question",
			"工具不可用时，在回复中提出问题并等待用户下一轮回答",
		} {
			if !strings.Contains(prompt, clause) {
				t.Errorf("missing clarification clause %q", clause)
			}
		}
	}
}

func TestPromptUsesDecisionToolWithoutForcedAlternatives(t *testing.T) {
	p := basePrompt()
	if !strings.Contains(p, "ask_user_question") || strings.Contains(p, "≥2 条") {
		t.Fatal("decision guidance missing or forced alternatives remain")
	}
	if !strings.Contains(p, "选择方案不授权具体写操作") {
		t.Fatal("approval boundary missing")
	}
}

func TestBasePromptIsFlatWithoutIntentTree(t *testing.T) {
	p := basePrompt()
	if strings.Contains(p, "工具选择决策树") || strings.Contains(p, "按用户意图分层") {
		t.Fatal("V4 P2 扁平提示词不应保留意图树")
	}
	if strings.Contains(p, "get_skill") {
		t.Fatal("Skill 正文取回工具应为 fetch_skill")
	}
	for _, want := range []string{
		"## 调查指引",
		"五个为什么",
		"## 多集群感知",
		"绝不把一个集群的数据静默改标",
		"## 影响面与波及范围",
		"**受影响**",
		"**已检查健康**",
		"**因其他原因变更**",
		"**未检查**",
		"推断 / 待验证",
		"## Kubernetes 调查指引",
		"## Skill 使用协议",
		"fetch_skill",
		"绝不猜测性拉取",
		"## 权限错误处理",
		"## 风格指南",
		"不要说“根据工具输出”",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("basePrompt 缺少扁平结构条款 %q", want)
		}
	}
}

func TestSystemPromptInjectsToolsetInstructionsAndSkillCatalog(t *testing.T) {
	reg := tools.NewRegistry()
	executed := 0
	if err := reg.Register(&stubTool{name: "kubectl", readonly: true, executed: &executed}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&stubTool{name: "fetch_skill", readonly: true, executed: &executed}); err != nil {
		t.Fatal(err)
	}
	ag := New(Options{Tools: reg, SkillCatalog: "\n\n## Skill 目录（本轮可用）\n* k8s-crashloop | description: 重启排查"})
	p := ag.systemPromptFor("native")
	if !strings.Contains(p, "### kubernetes/kubectl") {
		t.Fatal("可见工具的 toolset 指令未注入")
	}
	if strings.Contains(p, "### kubernetes/scan") {
		t.Fatal("不可见工具的 toolset 指令不应注入")
	}
	if !strings.Contains(p, "* k8s-crashloop | description: 重启排查") {
		t.Fatal("Skill 目录未注入")
	}
}
