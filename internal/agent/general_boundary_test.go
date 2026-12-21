package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestGeneralModeDeniesAccidentallyRegisteredTool(t *testing.T) {
	for _, batch := range []bool{false, true} {
		count := 0
		reg := tools.NewRegistry()
		if err := reg.Register(&stubTool{name: "write_probe", executed: &count}); err != nil {
			t.Fatal(err)
		}
		a := New(Options{Tools: reg, Session: &session.Session{ID: "general", UserID: "u", Mode: session.ModeGeneral}})
		result := a.executeTool(context.Background(), call("probe", "write_probe", `{}`), batch, nil)
		if count != 0 || result.ErrorCode != tools.ErrorPolicyDenied {
			t.Fatalf("batch=%v count=%d result=%+v", batch, count, result)
		}
	}
}

func TestGeneralModeAllowsOnlyReviewedLocalHelpers(t *testing.T) {
	reg := tools.NewRegistry()
	a := New(Options{Tools: reg, Session: &session.Session{ID: "general", UserID: "u", Mode: session.ModeGeneral}})
	a.turn = &session.Turn{ID: "turn", SessionID: "general", Status: session.TurnRunning, Input: "q"}
	plan := a.executeTool(context.Background(), call("plan", "update_plan", `{"items":[{"id":"a","title":"整理方案","status":"completed"}]}`), false, nil)
	if plan.ErrorCode == tools.ErrorPolicyDenied || !strings.Contains(plan.Text, "任务进度已更新") {
		t.Fatalf("update_plan denied in general mode: %+v", plan)
	}
	cacheRead := a.executeTool(context.Background(), call("cache", "read_tool_result", `{"ref":"x"}`), false, nil)
	if cacheRead.ErrorCode != tools.ErrorPolicyDenied {
		t.Fatalf("read_tool_result should be denied in general mode: %+v", cacheRead)
	}
	question := a.executeTool(context.Background(), call("ask", "ask_user_question", `{}`), false, nil)
	if question.ErrorCode == tools.ErrorPolicyDenied {
		t.Fatalf("ask_user_question denied in general mode: %+v", question)
	}
}

func TestGeneralModeBatchApproveNeverOpensApproval(t *testing.T) {
	count := 0
	reg := tools.NewRegistry()
	for _, name := range []string{"write_one", "write_two"} {
		if err := reg.Register(&stubTool{name: name, executed: &count}); err != nil {
			t.Fatal(err)
		}
	}
	approver := &stubApprover{choices: []string{ChoiceYes}}
	a := New(Options{
		Tools: reg, Approver: approver,
		Session: &session.Session{ID: "general", UserID: "u", Mode: session.ModeGeneral},
	})
	approved, declined, id := a.batchApprove(context.Background(), []llm.ToolCall{
		call("one", "write_one", `{}`), call("two", "write_two", `{}`),
	})
	if approver.calls != 0 || len(approved) != 0 || len(declined) != 0 || id != "" {
		t.Fatalf("general mode opened approval: calls=%d approved=%v declined=%v id=%q", approver.calls, approved, declined, id)
	}
}

func TestGeneralPromptDoesNotExposeClusterOrSkillCatalog(t *testing.T) {
	a := New(Options{
		Tools:   tools.NewRegistry(),
		Session: &session.Session{ID: "general", UserID: "u", Mode: session.ModeGeneral},
	})
	prompt := a.systemPromptFor("native")
	if !strings.Contains(prompt, "通用对话") || !strings.Contains(prompt, "没有执行工具") {
		t.Fatalf("general prompt missing boundary: %s", prompt)
	}
	for _, forbidden := range []string{"get_secret_value", "get_resource", "list_skills", "fetch_skill"} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("general prompt exposed %s: %s", forbidden, prompt)
		}
	}
}
