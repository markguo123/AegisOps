package agent

import (
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type scopedCreationTool struct{ *stubTool }

func (t scopedCreationTool) ScopedInputSchema(scope tools.AccessScope) (any, bool) {
	return t.InputSchema(), len(scope.Namespaces) > 0
}

func TestCreationCapabilityTracksScopedSchema(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(scopedCreationTool{&stubTool{name: "create_resource"}}); err != nil {
		t.Fatal(err)
	}
	a := New(Options{Tools: reg, Capabilities: CapabilityFacts{Mode: "cluster", CreateEnabled: true}})
	hasCreate := func() bool {
		for _, spec := range a.visibleSpecs() {
			if spec.Name == "create_resource" {
				return true
			}
		}
		return false
	}
	for _, mode := range []string{"native", "shim"} {
		a.AccessScope = &tools.AccessScope{}
		prompt := a.systemPromptFor(mode)
		if hasCreate() || !strings.Contains(prompt, "结构化资源创建：未启用") ||
			!strings.Contains(prompt, "扩缩容、重启等其他变更按各自工具与授权独立判断") {
			t.Fatalf("%s: hidden creation schema must not affect unrelated operations", mode)
		}
		a.AccessScope.Namespaces = []string{"dev"}
		if !hasCreate() || !strings.Contains(a.systemPromptFor(mode), "结构化资源创建：生成清单草稿") {
			t.Fatalf("%s: visible creation schema missing", mode)
		}
	}
}

// TestGeneralPromptCarriesProductKnowledgeAndScriptBoundary 锁住步骤 2 的
// 产品知识、草稿边界、脱敏与不可信输入口径同时进入通用对话提示词。
func TestGeneralPromptCarriesProductKnowledgeAndScriptBoundary(t *testing.T) {
	a := New(Options{Session: &session.Session{ID: "g", Mode: session.ModeGeneral}, Tools: tools.NewRegistry()})
	prompt := a.systemPromptFor("native")
	for _, want := range []string{
		"## 产品知识",
		"生成草稿不产生执行资格",
		"## 通用对话边界",
		"没有连接真实集群",
		"## 脚本与清单草稿",
		"所有环境相关值使用 <占位符>",
		"标注副作用、幂等性、失败回滚方式与验证步骤",
		"不得声称脚本已在任何环境执行",
		"## 脱敏与不可信输入",
		"<已脱敏>",
		"## 本轮生效的产品能力",
		"技术咨询和脚本、清单草稿始终可以提供",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("通用对话提示词缺少 %q", want)
		}
	}
	if strings.Contains(prompt, "集群读取与故障诊断：") {
		t.Fatal("通用对话不得渲染集群只读能力")
	}
}

// TestClusterPromptRendersConfiguredDisabledModules 锁住集群对话同样按生效
// 配置渲染未启用模块。
func TestClusterPromptRendersConfiguredDisabledModules(t *testing.T) {
	a := New(Options{
		Session: &session.Session{ID: "c", Mode: session.ModeCluster},
		Tools:   tools.NewRegistry(),
		Capabilities: CapabilityFacts{
			Mode: "cluster", ModelEnabled: true, ApprovalRequired: true, SkillCount: 3,
		},
	})
	prompt := a.systemPromptFor("native")
	for _, want := range []string{
		"结构化资源创建：未启用",
		"本轮无法使用容器诊断工具",
		"当前没有可用的产品排查技能",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("集群提示词缺少 %q", want)
		}
	}
	if strings.Contains(prompt, "外部 MCP 工具") {
		t.Fatal("隐藏模块不得进入集群提示词")
	}
}
