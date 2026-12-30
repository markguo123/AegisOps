package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type remoteDiagnosisTool struct {
	tools.Tool
	engine    *GeneralEngine
	run       controlclient.RunClaim
	namespace string
}

func registerRemoteDiagnosisTools(reg *tools.Registry, e *GeneralEngine, run controlclient.RunClaim, namespace string, disabled func(string) bool) error {
	switches := map[string]bool{}
	for _, name := range []string{"scan_cluster", "diagnose_resource", "diagnose_pod", "scan_pod", "diagnose_node", "diagnose_workload"} {
		switches[name] = disabled(name)
	}
	for _, tool := range tools.NewDiagnosisTools(nil, model.ScanOptions{}, switches) {
		if err := reg.Register(remoteDiagnosisTool{Tool: tool, engine: e, run: run, namespace: namespace}); err != nil {
			return err
		}
	}
	return nil
}

func (t remoteDiagnosisTool) OperationFacts(raw json.RawMessage) (tools.OperationFacts, error) {
	var q scanread.Query
	if err := decodeObjectArguments(raw, &q); err != nil {
		return tools.OperationFacts{}, err
	}
	q, err := q.Normalize(t.Name(), t.namespace)
	if err != nil {
		return tools.OperationFacts{}, err
	}
	return tools.OperationFacts{Targets: []authz.Target{q.Primary(t.Name(), "")}}, nil
}

func (t remoteDiagnosisTool) ScopedInputSchema(scope tools.AccessScope) (any, bool) {
	if tool, ok := t.Tool.(interface {
		ScopedInputSchema(tools.AccessScope) (any, bool)
	}); ok {
		return tool.ScopedInputSchema(scope)
	}
	if !scope.Advertises(tools.Capability{Domain: "kubernetes", Resource: "/pods", Action: "read"}) {
		return nil, false
	}
	return t.InputSchema(), true
}

func (t remoteDiagnosisTool) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var q scanread.Query
	if err := decodeObjectArguments(raw, &q); err != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "扫描参数无效"), nil
	}
	q, err := q.Normalize(t.Name(), t.namespace)
	if err != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "扫描范围或对象无效"), nil
	}
	return t.engine.readAggregate(ctx, t.run, t.Name(), q)
}

func (e *GeneralEngine) readAggregate(ctx context.Context, run controlclient.RunClaim, name string, q scanread.Query) (tools.ToolResult, error) {
	raw, _ := json.Marshal(q)
	call, err := e.beginToolCall(ctx, "aggregate-"+name, 0, string(raw))
	if err != nil {
		if rejected, ok := toolCallRejection(err); ok {
			return rejected, nil
		}
		return tools.ToolResult{}, err
	}
	proposal, err := e.API.ProposeScanRead(ctx, rand.Text(), run.RunID, run.ClaimGeneration, call, name, q)
	if err != nil {
		return resourceReadFailure(err)
	}
	view, err := e.waitExecution(ctx, run, proposal)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var receipt struct {
		Confirmed bool              `json:"confirmed"`
		Result    *tools.ToolResult `json:"resourceResult"`
		ExitCode  *int              `json:"exitCode"`
	}
	if view.Result == nil || json.Unmarshal(view.Result.Summary, &receipt) != nil || !receipt.Confirmed || receipt.Result == nil {
		return tools.ResultErrorWithCode(tools.ErrorToolFailed, "扫描未返回可确认结果"), nil
	}
	if view.Status != "succeeded" || receipt.ExitCode != nil && *receipt.ExitCode != 0 {
		if receipt.Result.ErrorCode == "" {
			receipt.Result.ErrorCode = tools.ErrorToolFailed
		}
	}
	if data, ok := receipt.Result.Data.(map[string]any); ok {
		data["executionId"] = proposal.ExecutionID
	}
	return *receipt.Result, nil
}
