package tools

import "context"

// toolCallContextKey 承载 Agent Loop 为本次工具调用分配的工具调用标识。
// 该标识是「同一次调用」的稳定身份：主动复查会产生新的标识，网络重试/恢复
// 必须复用原标识，因此只能由 Loop 在派发前写入，工具不得自行生成。
type toolCallContextKey struct{}

// WithToolCallID 把本次工具调用的稳定标识写入上下文。
func WithToolCallID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallContextKey{}, id)
}

// ToolCallID 读取本次工具调用的稳定标识；未注入时返回空字符串，
// 调用方需要自行回退到可复现的派生标识。
func ToolCallID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(toolCallContextKey{}).(string)
	return id
}