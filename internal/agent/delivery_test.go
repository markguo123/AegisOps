package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestSuccessfulReadonlyRepeatIsBlocked(t *testing.T) {
	executed := 0
	fl := &fakeLLM{responses: []*llm.ChatResponse{
		toolCallResp(call("c1", "get_pod", `{"name":"a"}`)),
		toolCallResp(call("c2", "get_pod", `{"name":"a"}`)),
		{Content: "结论"},
	}}
	a, sess := testAgent(t, fl, []tools.Tool{&stubTool{name: "get_pod", readonly: true, executed: &executed}}, nil)
	if _, _, err := a.Chat(context.Background(), "q"); err != nil {
		t.Fatal(err)
	}
	if executed != 1 {
		t.Fatalf("成功的只读调用不应重复执行: %d", executed)
	}
	var blocked *session.Message
	for i := range sess.Messages {
		if sess.Messages[i].ToolCallID == "c2" {
			blocked = &sess.Messages[i]
		}
	}
	if blocked == nil || !strings.Contains(blocked.Content, "已成功") {
		t.Fatalf("缺少重复调用拦截结果: %+v", blocked)
	}
	if blocked.ResultClass != tools.ResultClassBoundary {
		t.Fatalf("拦截应是 boundary 而不是 error: %s", blocked.ResultClass)
	}
}

func TestCapabilityDenialStopsIdenticalRetryAndKeepsInvocation(t *testing.T) {
	executed := 0
	reg := tools.NewRegistry()
	if err := reg.Register(&stubTool{name: "write_probe", executed: &executed}); err != nil {
		t.Fatal(err)
	}
	fl := &fakeLLM{responses: []*llm.ChatResponse{
		toolCallResp(call("c1", "write_probe", `{"target":"a"}`)),
		toolCallResp(call("c2", "write_probe", `{"target":"a"}`)),
		{Content: "改用只读方案继续"},
	}}
	a := New(Options{
		LLM: fl, Tools: reg, Session: &session.Session{ID: "capability"},
		ApprovalPolicy: &approval.Policy{RequireApproval: true}, MaxIterations: 5, MaxToolCalls: 10,
	})
	answer, _, err := a.Chat(context.Background(), "q")
	if err != nil {
		t.Fatal(err)
	}
	if answer != "改用只读方案继续" || executed != 0 {
		t.Fatalf("answer=%q executed=%d", answer, executed)
	}
	var first, second *session.Message
	for i := range a.Session.Messages {
		switch a.Session.Messages[i].ToolCallID {
		case "c1":
			first = &a.Session.Messages[i]
		case "c2":
			second = &a.Session.Messages[i]
		}
	}
	if first == nil || first.Command != `write_probe {"target":"a"}` {
		t.Fatalf("被拒调用必须保留完整 invocation: %+v", first)
	}
	if first.ResultClass != tools.ResultClassBoundary {
		t.Fatalf("能力拒绝不应报红: %s", first.ResultClass)
	}
	if second == nil || !strings.Contains(second.Content, "未成功") || second.Command == "" {
		t.Fatalf("同参数重试应首次即停并留痕: %+v", second)
	}
}

func TestOutputAndResultBudgets(t *testing.T) {
	if got := OutputBudget(128000, 0); got != 64000 {
		t.Fatalf("OutputBudget(128000,0) = %d", got)
	}
	if got := OutputBudget(1000000, 0); got != 120000 {
		t.Fatalf("OutputBudget(1000000,0) = %d", got)
	}
	if got := OutputBudget(128000, 8192); got != 8192 {
		t.Fatalf("模型真实上限必须封顶: %d", got)
	}
	if got := OutputBudget(65536, 0); got != 32768 {
		t.Fatalf("未声明上限时预留不得超过窗口一半: %d", got)
	}
	if got := ResultTokenLimit(128000); got != 19200 {
		t.Fatalf("ResultTokenLimit(128000) = %d", got)
	}
	if got := ResultTokenLimit(1000000); got != 25000 {
		t.Fatalf("ResultTokenLimit 上限 = %d", got)
	}
}