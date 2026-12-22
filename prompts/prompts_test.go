package prompts

import (
	"strings"
	"testing"
)

// 内嵌系统提示词随二进制发布，旧医疗语义一旦回流会直接改变模型可见文案。
func TestSystemPromptUsesUnifiedTerminology(t *testing.T) {
	p := SystemPrompt()
	if !strings.Contains(p, "巡检报告") {
		t.Fatal("系统提示词缺少统一术语「巡检报告」")
	}
	for _, legacy := range []string{"问诊", "体检"} {
		if strings.Contains(p, legacy) {
			t.Errorf("系统提示词仍包含旧术语 %q", legacy)
		}
	}
}
