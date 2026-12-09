package tools

import (
	"context"
	"strings"
	"testing"
)

type availStub struct {
	stubTool
	availability ToolAvailability
}

func (a *availStub) Availability(context.Context) ToolAvailability { return a.availability }

func TestUnavailableCatalogAndSchemaHiding(t *testing.T) {
	r := NewRegistry()
	_ = r.Register(&stubTool{name: "get_pod"})
	_ = r.Register(&availStub{stubTool: stubTool{name: "exec_pod"}, availability: ToolAvailability{
		State: AvailabilityDisabled, Reason: "agent.exec_pod.enabled=false", Remedy: "管理员开启开关", SetupURL: "docs/reference/V4配置入口.md",
	}})
	_ = r.Register(&availStub{stubTool: stubTool{name: "kubectl"}, availability: ToolAvailability{
		State: AvailabilityFailed, Reason: "kubectl 二进制不可用：not found in PATH",
	}})
	unavailable := r.Unavailable(context.Background())
	if len(unavailable) != 2 || unavailable[0].Name != "exec_pod" || unavailable[1].Name != "kubectl" {
		t.Fatalf("unavailable catalog: %+v", unavailable)
	}
	specs := r.SchemasForContext(context.Background(), nil)
	if len(specs) != 1 || specs[0].Name != "get_pod" {
		t.Fatalf("unavailable tools must be hidden from schemas: %+v", specs)
	}
	catalog := RenderUnavailableCatalog(unavailable)
	for _, want := range []string{"exec_pod", "DISABLED", "agent.exec_pod.enabled=false", "管理员开启开关", "docs/reference/V4配置入口.md", "kubectl", "FAILED", "not found in PATH", "必须把上面的错误原文告知用户"} {
		if !strings.Contains(catalog, want) {
			t.Errorf("catalog missing %q:\n%s", want, catalog)
		}
	}
	if RenderUnavailableCatalog(nil) != "" {
		t.Fatal("empty catalog must render nothing")
	}
}

func TestToolUnavailableIsBoundaryNotError(t *testing.T) {
	if got := ResultClass(ToolPresentation{Ok: false, ErrorCode: ErrorToolUnavailable}); got != ResultClassBoundary {
		t.Fatalf("TOOL_UNAVAILABLE class=%s, want boundary", got)
	}
}