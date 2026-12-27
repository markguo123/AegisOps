package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"k8s.io/apimachinery/pkg/util/validation"
)

type deploymentState struct {
	Namespace  string                              `json:"namespace"`
	Name       string                              `json:"name"`
	Replicas   *int32                              `json:"replicas,omitempty"`
	ApprovalID string                              `json:"approvalId,omitempty"`
	Write      *controlclient.RunExecutionProposal `json:"write,omitempty"`
}

func (e *GeneralEngine) deployment(ctx context.Context, client llm.LLMClient, run controlclient.RunClaim, checkpoint controlclient.RunCheckpoint, query string, allowScale bool) (string, Result, error) {
	progress := Result{Cursor: checkpoint.Cursor}
	var state deploymentState
	if checkpoint.Cursor == 0 {
		properties := map[string]any{"namespace": map[string]string{"type": "string"}, "name": map[string]string{"type": "string"}}
		description := "查询 Deployment 身份"
		if allowScale {
			properties["replicas"] = map[string]any{"type": "integer", "minimum": 0, "description": "仅在用户明确要求变更副本数时填写，需真人审批"}
			description += "或提议扩缩容"
		}
		schema := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"namespace", "name"}, "properties": properties}
		response, err := client.Chat(ctx, llm.ChatRequest{Messages: []llm.Message{
			{Role: "system", Content: "仅在用户指定单个 Deployment 名称和命名空间时调用工具。查询时省略 replicas。禁止猜测目标或副本数。"},
			{Role: "user", Content: query},
		}, Tools: []llm.ToolSpec{{Name: "deployment", Description: description, Parameters: schema}}})
		if err != nil {
			return "模型请求失败，本轮未派发操作。", progress, nil
		}
		if len(response.ToolCalls) != 1 || response.ToolCalls[0].Name != "deployment" {
			return "本轮未调用集群工具。", progress, nil
		}
		var args struct {
			Namespace, Name string
			Replicas        *int32
		}
		if json.Unmarshal(response.ToolCalls[0].Arguments, &args) != nil || len(validation.IsDNS1123Label(args.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(args.Name)) != 0 || args.Replicas != nil && *args.Replicas < 0 {
			return "目标或副本数无效，未派发操作。", progress, nil
		}
		if args.Replicas != nil && !allowScale {
			return "当前配置禁用了 Deployment 扩缩容，本轮未派发操作。", progress, nil
		}
		state.Namespace, state.Name, state.Replicas = args.Namespace, args.Name, args.Replicas
		raw, err := json.Marshal(state)
		if err != nil {
			return "", progress, err
		}
		progress.Cursor, err = e.API.SaveRunState(ctx, run, progress.Cursor, raw)
		if err != nil {
			return "", progress, err
		}
	} else if err := json.Unmarshal(checkpoint.State, &state); err != nil || state.Name == "" || state.Namespace == "" {
		return "", progress, errors.New("invalid deployment checkpoint")
	}
	if state.Write != nil && (state.Replicas == nil || state.ApprovalID == "" || state.ApprovalID != state.Write.ApprovalID) {
		return "", progress, errors.New("invalid scale approval checkpoint")
	}
	if state.Write == nil {
		if state.Replicas != nil && !allowScale {
			return "当前配置禁用了 Deployment 扩缩容，本轮未提议写操作。", progress, nil
		}
		read, err := e.API.ProposeDeploymentRead(ctx, rand.Text(), run.RunID, run.ClaimGeneration, "observe", state.Namespace, state.Name)
		if err != nil {
			return proposalFailure(progress, err)
		}
		view, err := e.waitExecution(ctx, run, read)
		if err != nil {
			return "", progress, err
		}
		if state.Replicas == nil || view.Status != "succeeded" {
			return deploymentReport(state, view, "读取"), progress, nil
		}
		write, err := e.API.ProposeDeploymentScale(ctx, rand.Text(), run.RunID, run.ClaimGeneration, "scale", state.Namespace, state.Name, read.ExecutionID, *state.Replicas)
		if err != nil {
			return proposalFailure(progress, err)
		}
		state.Write, state.ApprovalID = &write, write.ApprovalID
		raw, err := json.Marshal(state)
		if err != nil {
			return "", progress, err
		}
		receipt, err := e.API.WaitForRunApproval(ctx, rand.Text(), run.RunID, run.ClaimGeneration, progress.Cursor, raw)
		if err != nil {
			return "", progress, err
		}
		progress.Cursor = receipt.Cursor
		if receipt.Status == "waiting" {
			progress.Waiting = true
			return "", progress, nil
		}
	}
	view, err := e.waitExecution(ctx, run, *state.Write)
	if err != nil {
		return "", progress, err
	}
	return deploymentReport(state, view, fmt.Sprintf("扩缩至 %d 副本", *state.Replicas)), progress, nil
}

func proposalFailure(progress Result, err error) (string, Result, error) {
	var failure *controlclient.APIError
	if errors.As(err, &failure) && !failure.Retryable {
		return "API 拒绝了工具提议，未确认执行成功。", progress, nil
	}
	return "", progress, err
}

func deploymentReport(state deploymentState, view controlclient.RunExecutionView, operation string) string {
	summary := ""
	if view.Result != nil {
		summary = string(view.Result.Summary)
	}
	return fmt.Sprintf("Deployment %s/%s %s，执行状态 %s，结果 %s", state.Namespace, state.Name, operation, view.Status, summary)
}

func (e *GeneralEngine) waitExecution(ctx context.Context, run controlclient.RunClaim, proposal controlclient.RunExecutionProposal) (controlclient.RunExecutionView, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		view, err := e.API.ReadRunExecution(ctx, rand.Text(), run.RunID, run.ClaimGeneration, proposal)
		if err != nil || view.Result != nil {
			return view, err
		}
		switch view.Status {
		case "approved", "claimed", "running", "started", "pending_approval", "dispatching":
		default:
			return view, nil
		}
		select {
		case <-ctx.Done():
			return view, ctx.Err()
		case <-ticker.C:
		}
	}
}
