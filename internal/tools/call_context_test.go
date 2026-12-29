package tools

import (
	"context"
	"testing"
)

func TestToolCallIDRoundTrip(t *testing.T) {
	ctx := WithToolCallID(context.Background(), "call-abc123")
	if got := ToolCallID(ctx); got != "call-abc123" {
		t.Fatalf("ToolCallID = %q", got)
	}
}

func TestToolCallIDEmptyValueKeepsParent(t *testing.T) {
	base := WithToolCallID(context.Background(), "call-1")
	if got := ToolCallID(WithToolCallID(base, "")); got != "call-1" {
		t.Fatalf("empty id must not clear the existing call identity, got %q", got)
	}
}

func TestToolCallIDWithoutValue(t *testing.T) {
	if got := ToolCallID(context.Background()); got != "" {
		t.Fatalf("ToolCallID = %q, want empty", got)
	}
	//nolint:staticcheck // 明确验证 nil 上下文不会 panic。
	if got := ToolCallID(nil); got != "" {
		t.Fatalf("ToolCallID(nil) = %q, want empty", got)
	}
}