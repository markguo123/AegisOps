package tools

import (
	"strings"
	"testing"
)

func TestRenderToolsetInstructionsOnlyVisible(t *testing.T) {
	out := RenderToolsetInstructions(map[string]bool{"kubectl": true})
	if !strings.Contains(out, "## 工具集使用指令") || !strings.Contains(out, "### kubernetes/kubectl") {
		t.Fatalf("可见 kubectl 应注入对应 toolset 指令：%s", out)
	}
	if strings.Contains(out, "### kubernetes/scan") || strings.Contains(out, "### kubernetes/create") {
		t.Fatalf("不可见工具的 toolset 不应注入：%s", out)
	}
	if RenderToolsetInstructions(map[string]bool{}) != "" {
		t.Fatal("无可见工具时不应注入 toolset 指令")
	}
}

func TestRenderToolsetInstructionsLogsAndScan(t *testing.T) {
	out := RenderToolsetInstructions(map[string]bool{"get_logs": true, "scan_cluster": true})
	if !strings.Contains(out, "previous") {
		t.Fatal("logs 指令应包含 current/previous 统一日志流要求")
	}
	if !strings.Contains(out, "规则健康评分") {
		t.Fatal("scan 指令应包含双评分口径")
	}
}