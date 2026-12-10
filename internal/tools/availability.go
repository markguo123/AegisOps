package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/llm"
)

// 工具可用性三态（V4 P1 §3.2，借鉴 HolmesGPT prerequisites → ENABLED/DISABLED/FAILED）：
// DISABLED/FAILED 的工具从模型工具清单隐藏，但原因、补救步骤与 setup URL
// 仍列给模型；FAILED 额外要求把 error 原文抄进回复告知用户。
type AvailabilityState string

const (
	AvailabilityEnabled  AvailabilityState = "ENABLED"
	AvailabilityDisabled AvailabilityState = "DISABLED"
	AvailabilityFailed   AvailabilityState = "FAILED"
)

type ToolAvailability struct {
	State    AvailabilityState
	Reason   string
	Remedy   string
	SetupURL string
}

// AvailabilityProvider 由依赖外部前提（开关、二进制、连接）的工具实现。
// 未实现的工具恒为 ENABLED。求值必须轻量，不做远端写操作。
type AvailabilityProvider interface {
	Availability(ctx context.Context) ToolAvailability
}

type UnavailableTool struct {
	Name         string
	Availability ToolAvailability
}

// Unavailable 返回当前不可用的工具及可见原因（名字排序，顺序稳定）。
func (r *Registry) Unavailable(ctx context.Context) []UnavailableTool {
	var out []UnavailableTool
	for _, t := range r.All() {
		provider, ok := t.(AvailabilityProvider)
		if !ok {
			continue
		}
		a := provider.Availability(ctx)
		if a.State == AvailabilityDisabled || a.State == AvailabilityFailed {
			out = append(out, UnavailableTool{Name: t.Name(), Availability: a})
		}
	}
	return out
}

// SchemasForContext 在 SchemasFor 基础上隐藏不可用工具。
func (r *Registry) SchemasForContext(ctx context.Context, scope *AccessScope) []llm.ToolSpec {
	unavailable := map[string]bool{}
	for _, u := range r.Unavailable(ctx) {
		unavailable[u.Name] = true
	}
	specs := r.SchemasFor(scope)
	out := specs[:0]
	for _, s := range specs {
		if !unavailable[s.Name] {
			out = append(out, s)
		}
	}
	return out
}

// RenderUnavailableCatalog 把不可用工具目录渲染进系统提示词：
// 工具被隐藏，但能力边界对模型可见、可指导，不是暗箱。
func RenderUnavailableCatalog(entries []UnavailableTool) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## 当前不可用的工具（原因与补救）\n")
	b.WriteString("以下工具本轮未注册进工具清单，不要调用，也不要声称已使用。\n")
	for _, u := range entries {
		b.WriteString(fmt.Sprintf("- %s [%s]：%s", u.Name, u.Availability.State, u.Availability.Reason))
		if u.Availability.Remedy != "" {
			b.WriteString("；补救：" + u.Availability.Remedy)
		}
		if u.Availability.SetupURL != "" {
			b.WriteString("；配置入口：" + u.Availability.SetupURL)
		}
		if u.Availability.State == AvailabilityFailed {
			b.WriteString("。这是环境故障：必须把上面的错误原文告知用户，不要当作命令写错而重试")
		}
		b.WriteString("\n")
	}
	return b.String()
}