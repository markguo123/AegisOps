package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// kubectlReadTool 是模型侧唯一的受控只读 kubectl 入口（v3）。它只提交命令，
// 目标集群、命名空间和有限请求集由 API 依据会话与命令重新推导并冻结；
// Worker 再按冻结规格复核后经 Gateway 派发。任何不可证明只读、Secret、
// 描述类隐式请求都会被 API 拒绝，工具本身不扩大授权边界。
type kubectlReadTool struct {
	engine *GeneralEngine
	run    controlclient.RunClaim
}

func (kubectlReadTool) Name() string { return "kubectl" }

func (kubectlReadTool) Description() string {
	return "受控只读 kubectl：执行可证明只读的 get（单资源、列表、多资源、标签/字段选择器、分页）。单个具名 describe 仅返回主对象安全摘要并标注未查全，不执行隐式关联请求。日志使用绑定 Pod UID 的 get_logs。实际访问按当前身份逐请求授权；权限不足属于边界。events、top、explain、rollout、api-resources、version、edit、exec、apply 不在此只读版本中执行。"
}

func (kubectlReadTool) InputSchema() any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"command"},
		"properties": map[string]any{
			"command": map[string]string{"type": "string", "description": "完整的 kubectl 只读命令，可包含受支持的管道与过滤分支"},
		},
	}
}

// IsReadOnly 恒为真：该工具只接受 API 侧可证明只读的规范命令，
// 任何写入或无法约束的命令在提议阶段即被拒绝，不会进入派发。
func (kubectlReadTool) IsReadOnly(json.RawMessage) bool      { return true }
func (kubectlReadTool) Risk(json.RawMessage) model.RiskLevel { return model.RiskSafe }

func (t kubectlReadTool) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var input struct {
		Command string `json:"command"`
	}
	if err := decodeObjectArguments(args, &input); err != nil || strings.TrimSpace(input.Command) == "" {
		return tools.ResultError("kubectl 只读命令无效。"), nil
	}
	command := strings.TrimSpace(input.Command)
	call, err := t.engine.beginToolCall(ctx, "kubectl-read", 0, command)
	if err != nil {
		if rejection, ok := toolCallRejection(err); ok {
			return rejection, nil
		}
		return tools.ToolResult{}, err
	}
	proposal, err := t.engine.API.ProposeKubectlRead(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, command)
	if err != nil {
		return proposalToolResult(command, err), nil
	}
	view, err := t.engine.waitExecution(ctx, t.run, proposal)
	if err != nil {
		return proposalToolResult(command, err), nil
	}
	if view.Result == nil {
		return tools.ResultErrorWithCode(tools.ErrorSubmissionUnknown, "kubectl 查询结果尚未确认，请按原执行身份核对，不得重发。"), nil
	}
	var receipt struct {
		Confirmed  bool   `json:"confirmed"`
		ExitCode   *int   `json:"exitCode"`
		Stdout     string `json:"stdout"`
		Stderr     string `json:"stderr"`
		Truncated  bool   `json:"outputTruncated"`
		OutputNote string `json:"outputNote"`
	}
	if json.Unmarshal(view.Result.Summary, &receipt) != nil || !receipt.Confirmed {
		return tools.ResultErrorWithCode(tools.ErrorSubmissionUnknown, "kubectl 查询未获得可确认的观测，请按原执行身份核对，不得重发。"), nil
	}
	code := 0
	if receipt.ExitCode != nil {
		code = *receipt.ExitCode
	}
	result := executor.Result{Command: command, Stdout: receipt.Stdout, Stderr: receipt.Stderr, ExitCode: code}
	text := fmt.Sprintf("kubectl 只读查询完成，退出码 %d。", code)
	if code != 0 {
		text = fmt.Sprintf("kubectl 只读查询失败，退出码 %d，按失败留痕。", code)
	}
	if receipt.OutputNote != "" {
		text += receipt.OutputNote
	}
	return tools.ToolResult{Data: result, Text: text, Truncated: receipt.Truncated}, nil
}

// proposalToolResult 把提议/读取失败归一为稳定分类：策略拒绝与权限拒绝是
// 边界结果而不是故障；其余错误交由上层按工具失败处理。
func proposalToolResult(command string, err error) tools.ToolResult {
	var failure *controlclient.APIError
	if errors.As(err, &failure) {
		switch {
		case failure.Status == 403 && failure.Code == "POLICY_DENIED":
			return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "该命令不满足此入口的受控只读契约，未执行也未提交审批。资源查询使用受控 get 或规范资源入口，日志使用 get_logs；权限或禁用拒绝不得改道。")
		case failure.Status == 403:
			return tools.ResultErrorWithCode(tools.ErrorScopeDenied, "当前授权范围不允许该只读请求，命令未派发。这是权限边界，不是集群故障。")
		}
	}
	text := authorizationBoundary(err)
	if text != "" {
		return tools.ResultErrorWithCode(tools.ErrorScopeDenied, text)
	}
	return tools.ResultErrorWithCode(tools.ErrorToolFailed, fmt.Sprintf("kubectl 只读查询未派发：%s", command))
}

// authorizationBoundary 识别 Agent 侧授权拒绝，避免把权限边界汇报成故障。
func authorizationBoundary(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "denied") || strings.Contains(message, "forbidden") || strings.Contains(message, "unauthorized") ||
		strings.Contains(message, "not authorized") {
		return "当前授权范围不允许该请求，命令未派发。这是权限边界，不是集群故障。"
	}
	return ""
}
