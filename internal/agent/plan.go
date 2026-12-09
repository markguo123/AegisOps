package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// planTool 是回合级任务进度清单的声明入口（方案 14 §12.3）。
// 它是本地展示工具：不访问集群、不产生变更，只把模型明确给出的计划
// 转成 plan.updated 事件；底部任务栏与历史回放都以该事件为唯一依据，
// 平台不从工具调用记录推算计划或完成数。
type planTool struct{ agent *Agent }

func (*planTool) Name() string { return "update_plan" }
func (*planTool) Description() string {
	return "声明或更新本回合的任务进度清单。多步诊断/操作任务（预计多个目标、多次取证）开始时先提交完整计划；每项开始、完成、失败或跳过时再次调用更新状态。每项是用户能理解的诊断或操作目标（如「检查上一次退出原因和容器日志」），不是单次工具调用；同一目标内的多次查询不需要拆分。简单查询不要使用本工具。清单只用于向用户展示进度，不授予任何权限，写操作仍走审批。每次调用提交完整清单（含未变化项），保留仍适用的已完成项。"
}
func (*planTool) IsReadOnly(json.RawMessage) bool      { return true }
func (*planTool) Risk(json.RawMessage) model.RiskLevel { return model.RiskSafe }
func (*planTool) InputSchema() any {
	return map[string]any{
		"type": "object", "required": []string{"items"}, "additionalProperties": false,
		"properties": map[string]any{
			"items": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 12,
				"description": "完整任务清单，按执行顺序排列；id 在同一回合内保持稳定。",
				"items": map[string]any{
					"type": "object", "additionalProperties": false,
					"required": []string{"id", "title", "status"},
					"properties": map[string]any{
						"id":     map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
						"title":  map[string]any{"type": "string", "minLength": 1, "maxLength": 120, "description": "用户可理解的诊断/操作目标，不含工具名与内部参数。"},
						"status": map[string]any{"type": "string", "enum": []string{"pending", "running", "done", "failed", "skipped"}},
						"detail": map[string]any{"type": "string", "maxLength": 200, "description": "可选的一句话进展说明，不得包含敏感值。"},
					},
				},
			},
		},
	}
}

// normalizePlanStatus 宽容收敛常见同义写法到 schema 枚举（V4 P1 §3.5(3)）；
// schema 与提示词的枚举文本保持一致，这里只做输入侧 coercion。
func normalizePlanStatus(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "in_progress", "in-progress", "doing":
		return string(sse.PlanItemRunning)
	case "completed", "complete", "finished":
		return string(sse.PlanItemDone)
	case "todo", "queued":
		return string(sse.PlanItemPending)
	case "cancelled", "canceled":
		return string(sse.PlanItemSkipped)
	case "error", "failure":
		return string(sse.PlanItemFailed)
	}
	return s
}

func (t *planTool) Execute(ctx context.Context, input json.RawMessage) (tools.ToolResult, error) {
	a := t.agent
	if a.turn == nil {
		return tools.ResultError("update_plan requires an active turn"), nil
	}
	var request struct {
		Items []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"items"`
	}
	if err := json.Unmarshal(a.safeArguments(input), &request); err != nil {
		return tools.ResultError("invalid plan payload"), nil
	}
	if len(request.Items) == 0 || len(request.Items) > 12 {
		return tools.ResultError("plan requires 1-12 items"), nil
	}
	seen := map[string]bool{}
	items := make([]sse.PlanItem, 0, len(request.Items))
	for _, raw := range request.Items {
		id := strings.TrimSpace(raw.ID)
		title := strings.TrimSpace(raw.Title)
		if id == "" || title == "" {
			return tools.ResultError("plan item requires non-empty id and title"), nil
		}
		if seen[id] {
			return tools.ResultError("duplicate plan item id: " + id), nil
		}
		seen[id] = true
		status := sse.PlanItemStatus(normalizePlanStatus(raw.Status))
		switch status {
		case sse.PlanItemPending, sse.PlanItemRunning, sse.PlanItemDone, sse.PlanItemFailed, sse.PlanItemSkipped:
		default:
			return tools.ResultError("invalid plan item status: " + raw.Status), nil
		}
		items = append(items, sse.PlanItem{ID: id, Title: title, Status: status, Detail: strings.TrimSpace(raw.Detail)})
	}
	now := time.Now().UTC()
	a.flowPlanRevision++
	plan := &sse.TurnPlan{TurnID: a.turn.ID, Items: items, Revision: a.flowPlanRevision, UpdatedAt: &now}
	a.flowPlan(ctx, plan)
	done := 0
	for _, item := range items {
		if item.Status == sse.PlanItemDone {
			done++
		}
	}
	return tools.ToolResult{
		Data: plan,
		Text: fmt.Sprintf("任务进度已更新：已完成 %d/%d", done, len(items)),
	}, nil
}