package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type createResourceTool struct {
	engine *GeneralEngine
	run    controlclient.RunClaim
}

func (createResourceTool) Name() string { return "create_resource" }
func (createResourceTool) Description() string {
	return "先用 mode=dry_run 校验最终 YAML/JSON 清单，取得持久 proposal_id。再用 mode=apply 提交同一提案并等待发起人真人确认。内容改变需重新预演，已存在对象请使用变更入口。Secret 仅接受平台占位符。"
}
func (createResourceTool) InputSchema() any {
	return tools.NewCreateTool(tools.CreateOptions{}, nil, nil, "schema").InputSchema()
}
func (createResourceTool) PlatformExecution() bool { return true }
func (createResourceTool) IsReadOnly(raw json.RawMessage) bool {
	var q operationplan.CreateQuery
	return json.Unmarshal(raw, &q) == nil && q.Mode != "apply"
}
func (t createResourceTool) Risk(raw json.RawMessage) model.RiskLevel {
	if t.IsReadOnly(raw) {
		return model.RiskSafe
	}
	return model.RiskHigh
}
func (t createResourceTool) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var q operationplan.CreateQuery
	if decodeObjectArguments(raw, &q) != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "创建参数无效"), nil
	}
	if q.Mode == "" {
		q.Mode = "dry_run"
	}
	if q.Mode != "dry_run" && q.Mode != "apply" || q.Mode == "dry_run" && q.Manifest == "" || q.Mode == "apply" && q.ProposalID == "" {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "请提供清单或已验证的提案"), nil
	}
	identity, _ := json.Marshal(q)
	call, err := t.engine.beginToolCall(ctx, "create-"+q.Mode, 0, string(identity))
	if err != nil {
		return tools.ToolResult{}, err
	}
	p, err := t.engine.API.ProposeCreate(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, q)
	if err != nil {
		return resourceReadFailure(err)
	}
	if q.Mode == "apply" {
		return deferredProposal(p), nil
	}
	view, err := t.engine.waitExecution(ctx, t.run, p)
	if err != nil {
		return tools.ToolResult{}, err
	}
	result := executionReceipt(view)
	if data, ok := result.Data.(map[string]any); ok {
		data["proposal_id"] = p.ExecutionID
		data["proposalId"] = p.ExecutionID
		data["next"] = "需要创建时携带此 proposal_id 提交 mode=apply，平台将逐次请求真人确认"
	}
	return result, nil
}
