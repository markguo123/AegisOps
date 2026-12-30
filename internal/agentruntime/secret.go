package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

type secretTool struct {
	engine    *GeneralEngine
	run       controlclient.RunClaim
	info      bool
	namespace string
}

func (t secretTool) base() tools.Tool {
	if t.info {
		return ktools.NewSecretInfoTool(nil)
	}
	return ktools.NewSecretValueTool(nil, nil)
}
func (t secretTool) Name() string                    { return t.base().Name() }
func (t secretTool) Description() string             { return t.base().Description() }
func (t secretTool) InputSchema() any                { return t.base().InputSchema() }
func (t secretTool) IsReadOnly(json.RawMessage) bool { return t.info }
func (t secretTool) Risk(json.RawMessage) model.RiskLevel {
	if t.info {
		return model.RiskSafe
	}
	return model.RiskHigh
}
func (t secretTool) PlatformExecution() bool { return true }
func (t secretTool) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var q secretread.Query
	if decodeObjectArguments(raw, &q) != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "Secret 参数无效"), nil
	}
	q, e := q.Normalize(t.info, t.namespace)
	if e != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, e.Error()), nil
	}
	identity, _ := json.Marshal(q)
	var pending []tools.DeferredExecution
	keys := q.Keys
	if t.info {
		keys = []string{""}
	}
	for i, key := range keys {
		one := q
		one.Keys = []string{key}
		if t.info {
			one.Keys = nil
		}
		call, e := t.engine.beginToolCall(ctx, "secret-read", i, string(identity))
		if e != nil {
			return tools.ToolResult{}, e
		}
		p, e := t.engine.API.ProposeSecret(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, t.Name(), one)
		if e != nil {
			return resourceReadFailure(e)
		}
		if t.info {
			v, e := t.engine.waitExecution(ctx, t.run, p)
			if e != nil {
				return tools.ToolResult{}, e
			}
			return executionReceipt(v), nil
		}
		pending = append(pending, tools.DeferredExecution{ApprovalID: p.ApprovalID, ExecutionID: p.ExecutionID, SpecDigest: p.SpecDigest, Purpose: "secret"})
	}
	first := pending[0]
	first.Related = pending[1:]
	return tools.ToolResult{Deferred: &first, Text: "等待逐 key 真人同意"}, nil
}
func (e *GeneralEngine) receiveSecret(ctx context.Context, run controlclient.RunClaim, p tools.DeferredExecution) (tools.ToolResult, error) {
	private, public, err := secretread.NewReceiver()
	if err != nil {
		return tools.ToolResult{}, err
	}
	defer clear(private[:])
	if _, err = e.API.SecretConsumer(ctx, run.RunID, run.ClaimGeneration, p.ExecutionID, public, false); err != nil {
		return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "临时通道已失效，需要重新逐 key 同意，未重复读取"), nil
	}
	v, err := e.waitExecution(ctx, run, controlclient.RunExecutionProposal{ExecutionID: p.ExecutionID, SpecDigest: p.SpecDigest, ApprovalID: p.ApprovalID})
	if err != nil {
		return tools.ToolResult{}, err
	}
	safe := executionReceipt(v)
	if v.Status != "succeeded" {
		return safe, nil
	}
	d, err := e.API.SecretConsumer(ctx, run.RunID, run.ClaimGeneration, p.ExecutionID, public, true)
	if err != nil {
		return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "当轮 Secret 交付不可恢复，需要重新逐 key 同意"), nil
	}
	if d.Result == nil {
		return tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "当轮 Secret 回执无效"), nil
	}
	return secretread.Open(private, public, p.SpecDigest, d.Ciphertext, *d.Result)
}
