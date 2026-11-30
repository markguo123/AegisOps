package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// planFlowCapture 记录 Agent 发出的语义事件，验证 plan.updated 契约。
type planFlowCapture struct{ events []sse.Event }

func (f *planFlowCapture) Emit(_ context.Context, e sse.Event) {
	f.events = append(f.events, e)
}

func (f *planFlowCapture) plans() []*sse.TurnPlan {
	var out []*sse.TurnPlan
	for _, e := range f.events {
		if e.EventType != sse.EventPlanUpdated {
			continue
		}
		d, ok := e.Data.(sse.PlanUpdatedData)
		if !ok || d.Plan == nil {
			continue
		}
		if e.TurnID != d.Plan.TurnID {
			panic("plan.updated turn_id mismatch")
		}
		out = append(out, d.Plan)
	}
	return out
}

func TestUpdatePlanEmitsPlanUpdated(t *testing.T) {
	fl := &fakeLLM{responses: []*llm.ChatResponse{
		toolCallResp(call("p1", "update_plan", `{"items":[{"id":"a","title":"确认哪些 Pod 在重启","status":"done"},{"id":"b","title":"检查上一次退出原因和容器日志","status":"running"},{"id":"c","title":"对照本次发布变更","status":"pending"}]}`)),
		toolCallResp(call("p2", "update_plan", `{"items":[{"id":"a","title":"确认哪些 Pod 在重启","status":"done"},{"id":"b","title":"检查上一次退出原因和容器日志","status":"done"},{"id":"c","title":"对照本次发布变更","status":"running"}]}`)),
		{Content: "根因：镜像入口命令错误"},
	}}
	a, sess := testAgent(t, fl, nil, nil)
	capture := &planFlowCapture{}
	a.Flow = capture
	if _, _, err := a.Chat(context.Background(), "订单服务为什么一直重启？"); err != nil {
		t.Fatal(err)
	}
	plans := capture.plans()
	if len(plans) != 2 {
		t.Fatalf("plan.updated count = %d, want 2", len(plans))
	}
	if plans[0].Revision != 1 || plans[1].Revision != 2 {
		t.Fatalf("revisions = %d/%d, want 1/2", plans[0].Revision, plans[1].Revision)
	}
	first := plans[0]
	if len(first.Items) != 3 || first.Items[0].Status != sse.PlanItemDone || first.Items[1].Status != sse.PlanItemRunning || first.Items[2].Status != sse.PlanItemPending {
		t.Fatalf("first plan items: %+v", first.Items)
	}
	if first.Items[1].Title != "检查上一次退出原因和容器日志" {
		t.Fatalf("title = %q", first.Items[1].Title)
	}
	if plans[1].Items[1].Status != sse.PlanItemDone {
		t.Fatalf("second plan should mark item b done: %+v", plans[1].Items)
	}
	// 工具结果向模型回报完成数，会话消息保留可读摘要（首次更新为 1/3）。
	var toolText string
	for _, m := range sess.Messages {
		if m.Type == "tool-call-response" && m.Name == "update_plan" {
			toolText = m.Content
			break
		}
	}
	if !strings.Contains(toolText, "已完成 1/3") {
		t.Fatalf("tool result missing progress summary: %q", toolText)
	}
}

func TestUpdatePlanRejectsInvalidItems(t *testing.T) {
	cases := map[string]string{
		"empty":         `{"items":[]}`,
		"duplicate id":  `{"items":[{"id":"a","title":"x","status":"pending"},{"id":"a","title":"y","status":"pending"}]}`,
		"bad status":    `{"items":[{"id":"a","title":"x","status":"finished"}]}`,
		"missing title": `{"items":[{"id":"a","title":" ","status":"pending"}]}`,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			fl := &fakeLLM{responses: []*llm.ChatResponse{
				toolCallResp(call("p1", "update_plan", args)),
				{Content: "结束"},
			}}
			a, sess := testAgent(t, fl, nil, nil)
			capture := &planFlowCapture{}
			a.Flow = capture
			if _, _, err := a.Chat(context.Background(), "诊断"); err != nil {
				t.Fatal(err)
			}
			if len(capture.plans()) != 0 {
				t.Fatal("invalid plan must not emit plan.updated")
			}
			var found bool
			for _, m := range sess.Messages {
				if m.Type == "tool-call-response" && m.Name == "update_plan" && strings.Contains(m.Content, "错误") {
					found = true
				}
			}
			if !found {
				t.Fatal("invalid plan should return a tool error to the model")
			}
		})
	}
}

func TestUpdatePlanIsLocalReadOnlyTool(t *testing.T) {
	a, _ := testAgent(t, &fakeLLM{}, nil, nil)
	tool, ok := a.Tools.Lookup("update_plan")
	if !ok {
		t.Fatal("update_plan not registered")
	}
	if !tool.IsReadOnly(nil) || tool.Risk(nil) != "SAFE" {
		t.Fatalf("update_plan must be read-only SAFE, got risk %q", tool.Risk(nil))
	}
	// 无 namespace 授权也允许使用（本地展示工具）。
	scope := tools.AccessScope{Namespaces: nil}
	if err := scope.Check("update_plan", nil); err != nil {
		t.Fatalf("scope check: %v", err)
	}
	// 平台授权路径（Registry.Authorize）同样放行：缺少能力声明会返回 UNSUPPORTED。
	if err := a.Tools.Authorize(tools.AccessScope{}, "update_plan", nil); err != nil {
		t.Fatalf("platform authorize: %v", err)
	}
}