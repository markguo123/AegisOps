package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type kubectlOperationTool struct {
	kubectlReadTool
	disabled func(string) bool
}

func (kubectlOperationTool) PlatformExecution() bool { return true }
func (kubectlOperationTool) IsReadOnly(raw json.RawMessage) bool {
	var args struct {
		Command string `json:"command"`
	}
	return decodeObjectArguments(raw, &args) == nil && cmdplan.Analyze(args.Command).ProvablyReadOnly
}
func (kubectlOperationTool) Risk(raw json.RawMessage) model.RiskLevel {
	var args struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(raw, &args)
	return approval.ClassifyCommand(args.Command)
}
func (kubectlOperationTool) Description() string {
	return "执行受控 kubectl 查询与变更。写操作、扩缩容和非交互 exec 逐次由发起人确认，目标与参数由平台冻结。创建使用 create_resource。权限或审批拒绝后停止改道，结果未知时先核对原执行。"
}

func (t kubectlOperationTool) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var args struct {
		Command string `json:"command"`
	}
	if decodeObjectArguments(raw, &args) != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "命令参数无效"), nil
	}
	if cmdplan.Analyze(args.Command).ProvablyReadOnly {
		return t.kubectlReadTool.Execute(ctx, raw)
	}
	if _, matched, err := cmdplan.ParseKubectlExec(args.Command); matched {
		if err != nil {
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, err.Error()), nil
		}
		call, err := t.engine.beginToolCall(ctx, "pod-exec", 0, args.Command)
		if err != nil {
			return tools.ToolResult{}, err
		}
		p, err := t.engine.API.ProposePodExec(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, args.Command)
		if err != nil {
			return resourceReadFailure(err)
		}
		return deferredProposal(p), nil
	}
	if scale, ok := executor.ParseDeploymentScale(args.Command); ok {
		if t.disabled("scale_deployment") || t.disabled("get_resource") || t.disabled("get_deployment") {
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "扩缩容或前置读取已禁用"), nil
		}
		call, err := t.engine.beginToolCall(ctx, "scale-observe", 0, args.Command)
		if err != nil {
			return tools.ToolResult{}, err
		}
		read, err := t.engine.API.ProposeDeploymentRead(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, scale.Namespace, scale.Name)
		if err != nil {
			return resourceReadFailure(err)
		}
		view, err := t.engine.waitExecution(ctx, t.run, read)
		if err != nil {
			return tools.ToolResult{}, err
		}
		if view.Status != "succeeded" {
			return executionReceipt(view), nil
		}
		call, err = t.engine.beginToolCall(ctx, "scale-write", 1, args.Command)
		if err != nil {
			return tools.ToolResult{}, err
		}
		p, err := t.engine.API.ProposeDeploymentScale(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, scale.Namespace, scale.Name, read.ExecutionID, scale.Replicas)
		if err != nil {
			return resourceReadFailure(err)
		}
		return deferredProposal(p), nil
	}
	call, err := t.engine.beginToolCall(ctx, "operation-prepare", 0, args.Command)
	if err != nil {
		return tools.ToolResult{}, err
	}
	prepared, err := t.engine.API.ProposeOperation(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, args.Command, "")
	if err != nil {
		return resourceReadFailure(err)
	}
	view, err := t.engine.waitExecution(ctx, t.run, prepared)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if view.Status != "succeeded" {
		return executionReceipt(view), nil
	}
	call, err = t.engine.beginToolCall(ctx, "operation-apply", 1, args.Command)
	if err != nil {
		return tools.ToolResult{}, err
	}
	p, err := t.engine.API.ProposeOperation(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, args.Command, prepared.ExecutionID)
	if err != nil {
		return resourceReadFailure(err)
	}
	return deferredProposal(p), nil
}

func deferredProposal(p controlclient.RunExecutionProposal) tools.ToolResult {
	if p.ApprovalID == "" {
		return tools.ResultErrorWithCode(tools.ErrorConflict, "本次操作缺少持久审批绑定，未继续派发")
	}
	return tools.ToolResult{Deferred: &tools.DeferredExecution{ApprovalID: p.ApprovalID, ExecutionID: p.ExecutionID, SpecDigest: p.SpecDigest}, Text: "等待发起人确认本次操作"}
}

func executionReceipt(view controlclient.RunExecutionView) tools.ToolResult {
	if view.Result == nil {
		return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "本次操作未执行，审批已拒绝、取消或失效")
	}
	var receipt struct {
		Confirmed      bool              `json:"confirmed"`
		ExitCode       *int              `json:"exitCode"`
		ResourceResult *tools.ToolResult `json:"resourceResult"`
	}
	if json.Unmarshal(view.Result.Summary, &receipt) != nil || !receipt.Confirmed {
		result := tools.ResultErrorWithCode(tools.ErrorSubmissionUnknown, "操作结果未知，需按原执行核对，禁止重发")
		if receipt.ResourceResult != nil {
			result.Data = receipt.ResourceResult.Data
		}
		return result
	}
	if receipt.ResourceResult != nil {
		return *receipt.ResourceResult
	}
	var data map[string]any
	_ = json.Unmarshal(view.Result.Summary, &data)
	result := tools.ToolResult{Data: data, Text: "操作回执已取得"}
	if view.Status != "succeeded" || receipt.ExitCode != nil && *receipt.ExitCode != 0 {
		result.ErrorCode = tools.ErrorToolFailed
	}
	return result
}
