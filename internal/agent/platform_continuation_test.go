package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type platformPendingTool struct{ calls int }

func (t *platformPendingTool) Name() string                         { return "kubectl" }
func (t *platformPendingTool) Description() string                  { return "test platform execution" }
func (t *platformPendingTool) InputSchema() any                     { return map[string]any{"type": "object"} }
func (t *platformPendingTool) IsReadOnly(json.RawMessage) bool      { return false }
func (t *platformPendingTool) Risk(json.RawMessage) model.RiskLevel { return model.RiskHigh }
func (t *platformPendingTool) PlatformExecution() bool              { return true }
func (t *platformPendingTool) Execute(context.Context, json.RawMessage) (tools.ToolResult, error) {
	t.calls++
	return tools.ToolResult{Deferred: &tools.DeferredExecution{ApprovalID: "approval", ExecutionID: "execution", SpecDigest: "bound"}}, nil
}

func TestPlatformToolSuspendsExistingLoop(t *testing.T) {
	tool := &platformPendingTool{}
	registry := tools.NewRegistry()
	if err := registry.Register(tool); err != nil {
		t.Fatal(err)
	}
	llmClient := &fakeLLM{responses: []*llm.ChatResponse{toolCallResp(call("call", "kubectl", `{"command":"kubectl scale deployment/api -n prod --replicas=2"}`))}}
	var saved []llm.Message
	a := New(Options{LLM: llmClient, Tools: registry, Session: &session.Session{ID: "session", Mode: session.ModeCluster}, MaxIterations: 3, SuspendTool: func(ctx context.Context, call llm.ToolCall, pending tools.DeferredExecution, messages []llm.Message, remaining int) error {
		if pending.ApprovalID != "approval" || call.ID == "" || remaining != 2 {
			t.Fatal("invalid continuation binding")
		}
		saved = messages
		return nil
	}})
	if _, _, err := a.Chat(t.Context(), "scale api"); !errors.Is(err, ErrToolSuspended) {
		t.Fatalf("did not suspend: %v", err)
	}
	if tool.calls != 1 || len(saved) < 2 || len(saved[len(saved)-1].ToolCalls) != 1 {
		t.Fatal("tool context not saved")
	}
	saved = append(saved, llm.Message{Role: "tool", ToolCallID: saved[len(saved)-1].ToolCalls[0].ID, Content: "declined; no dispatch"})
	continuing := &fakeLLM{responses: []*llm.ChatResponse{{Content: "操作已拒绝，未执行。"}}}
	a = New(Options{LLM: continuing, Tools: registry, Session: &session.Session{ID: "session", Mode: session.ModeCluster}, MaxIterations: 1, Continuation: saved})
	if _, _, err := a.Chat(t.Context(), "scale api"); err != nil {
		t.Fatal(err)
	}
	if tool.calls != 1 {
		t.Fatal("suspended operation was replayed")
	}
}

func TestContinuationSecretIsOnlyInNextModelRequest(t *testing.T) {
	const secret = "unique-diagnostic-value-74"
	executed := 0
	registry := tools.NewRegistry()
	registry.Register(&stubTool{name: "get_resource", readonly: true, executed: &executed})
	model := &fakeLLM{responses: []*llm.ChatResponse{toolCallResp(call("read", "get_resource", `{}`)), {Content: "result " + secret}}}
	sess := &session.Session{ID: "session", Mode: session.ModeCluster}
	a := New(Options{LLM: model, Tools: registry, Session: sess, MaxIterations: 2, Continuation: []llm.Message{{Role: "system", Content: "diagnose"}, {Role: "user", Content: "check"}, {Role: "assistant", ToolCalls: []llm.ToolCall{call("approved", "get_secret_value", `{}`)}}, {Role: "tool", ToolCallID: "approved", Content: "safe metadata"}}, ContinuationSecretCallID: "approved", ContinuationSecret: &tools.ToolResult{Data: map[string]any{"key": "token"}, ModelOnly: map[string]string{"value": secret}, SensitiveValues: []string{secret}}})
	answer, _, err := a.Chat(t.Context(), "check")
	if err != nil {
		t.Fatal(err)
	}
	if len(model.captured) != 2 {
		t.Fatalf("requests %d", len(model.captured))
	}
	first, _ := json.Marshal(model.captured[0])
	second, _ := json.Marshal(model.captured[1])
	persisted, _ := json.Marshal(sess)
	if !strings.Contains(string(first), secret) || strings.Contains(string(second), secret) || strings.Contains(string(persisted), secret) || strings.Contains(answer, secret) {
		t.Fatal("current-only Secret boundary violated")
	}
}
func TestContinuationUnknownWriteBlocksFurtherMutation(t *testing.T) {
	tool := &platformPendingTool{}
	registry := tools.NewRegistry()
	registry.Register(tool)
	model := &fakeLLM{responses: []*llm.ChatResponse{toolCallResp(call("next", "kubectl", `{"command":"kubectl label pod/api -n prod a=b"}`)), {Content: "结果未知，未重复执行。"}}}
	a := New(Options{LLM: model, Tools: registry, Session: &session.Session{ID: "session", Mode: session.ModeCluster}, MaxIterations: 2, ContinuationUnknownWrite: true})
	if _, _, err := a.Chat(t.Context(), "继续"); err != nil {
		t.Fatal(err)
	}
	if tool.calls != 0 {
		t.Fatal("mutation followed unknown dispatch")
	}
}
