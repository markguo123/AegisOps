package controlclient

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// RunClaim contains only the safe run input and its current execution fence.
type RunClaim struct {
	RunID           string          `json:"runId"`
	ClaimGeneration int64           `json:"claimGeneration"`
	LeaseUntil      time.Time       `json:"leaseUntil"`
	Revision        int64           `json:"revision"`
	OwnerType       string          `json:"ownerType"`
	OwnerID         string          `json:"ownerId"`
	Input           json.RawMessage `json:"input"`
	ModelID         string          `json:"modelId"`
	Skills          json.RawMessage `json:"skills"`
	GoalID          string          `json:"goalId"`
	GoalVersion     int64           `json:"goalVersion"`
	StepID          string          `json:"stepId"`
	BudgetUsed      int64           `json:"budgetUsed"`
	RecoveryReason  string          `json:"recoveryReason"`
}

type RunCheckpoint struct {
	State    json.RawMessage `json:"checkpoint"`
	Cursor   int64           `json:"cursor"`
	Revision int64           `json:"revision"`
}

type RunCompletion struct {
	Cursor   int64  `json:"cursor"`
	Revision int64  `json:"revision"`
	Status   string `json:"status"`
}

type RunExecutionProposal struct {
	ApprovalID  string `json:"approvalId,omitempty"`
	ExecutionID string `json:"executionId"`
	Status      string `json:"status"`
	SpecDigest  string `json:"specDigest"`
}

type RunExecutionView struct {
	Status     string `json:"status"`
	SpecDigest string `json:"specDigest"`
	DispatchID string `json:"dispatchId"`
	Revision   int64  `json:"revision"`
	Result     *struct {
		ID           string          `json:"resultId"`
		Status       string          `json:"status"`
		Summary      json.RawMessage `json:"summary"`
		EvidenceRefs []string        `json:"evidenceRefs"`
		OutputRef    string          `json:"outputRef"`
	} `json:"result"`
}

func (c *Client) ProposeDeploymentRead(ctx context.Context, key, runID string, generation int64, toolCallID, namespace, name string) (RunExecutionProposal, error) {
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "get_deployment", map[string]any{"namespace": namespace, "name": name})
}

func (c *Client) ProposePodRead(ctx context.Context, key, runID string, generation int64, toolCallID, namespace, name string) (RunExecutionProposal, error) {
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "get_pod", map[string]any{"namespace": namespace, "name": name})
}

func (c *Client) ProposeResourceRead(ctx context.Context, key, runID string, generation int64, toolCallID, tool string, q ktools.RemoteReadQuery) (RunExecutionProposal, error) {
	if !ktools.RemoteReadName(tool) {
		return RunExecutionProposal{}, errors.New("unsupported read")
	}
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, tool, map[string]any{"readQuery": q})
}

func (c *Client) ProposeOperation(ctx context.Context, key, runID string, generation int64, call, command, source string) (RunExecutionProposal, error) {
	var receipt RunExecutionProposal
	tool, version := operationplan.PrepareTool, "1"
	if source != "" {
		tool, version = "kubectl", operationplan.Version
	}
	body := map[string]any{"claimGeneration": generation, "toolCallId": call, "executionSpec": map[string]any{"toolName": tool, "toolVersion": version, "arguments": map[string]any{"operation": operationplan.Proposal{Command: command, Source: source}}}}
	code, err := c.post(ctx, runPath(runID, "executions"), key, body, &receipt)
	if err != nil {
		return receipt, err
	}
	if code != 200 || receipt.ExecutionID == "" || receipt.SpecDigest == "" || source != "" && receipt.ApprovalID == "" {
		return RunExecutionProposal{}, errors.New("invalid operation proposal")
	}
	return receipt, nil
}

func (c *Client) ProposeCreate(ctx context.Context, key, runID string, generation int64, call string, query operationplan.CreateQuery) (RunExecutionProposal, error) {
	tool := "create_validate"
	if query.Mode == "apply" {
		tool = "create_resource"
	}
	return c.proposeClusterObject(ctx, key, runID, generation, call, tool, map[string]any{"create": query})
}

func (c *Client) ProposeScanRead(ctx context.Context, key, runID string, generation int64, call, tool string, q scanread.Query) (RunExecutionProposal, error) {
	if !scanread.Name(tool) {
		return RunExecutionProposal{}, errors.New("unsupported aggregate read")
	}
	return c.proposeClusterObject(ctx, key, runID, generation, call, tool, map[string]any{"scanQuery": q})
}

func (c *Client) ProposePodCandidates(ctx context.Context, key, runID string, generation int64, toolCallID, namespace, prefix string) (RunExecutionProposal, error) {
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "get_pods", map[string]any{"namespace": namespace, "name": prefix})
}

func (c *Client) ProposeNamespaceEvents(ctx context.Context, key, runID string, generation int64, toolCallID, namespace string) (RunExecutionProposal, error) {
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "get_events", map[string]any{"namespace": namespace})
}

func (c *Client) ProposeFilteredNamespaceEvents(ctx context.Context, key, runID string, generation int64, toolCallID, namespace string, query model.KubernetesEventQuery) (RunExecutionProposal, error) {
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "get_events", map[string]any{"namespace": namespace, "eventQuery": query})
}

func (c *Client) ProposePodEvents(ctx context.Context, key, runID string, generation int64, toolCallID, namespace, name, observationID string) (RunExecutionProposal, error) {
	if !workloadidentity.Identifier(observationID) {
		return RunExecutionProposal{}, errors.New("invalid Pod observation ID")
	}
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "get_events", map[string]any{
		"namespace": namespace, "name": name, "observationId": observationID,
	})
}

func (c *Client) ProposePodExec(ctx context.Context, key, runID string, generation int64, toolCallID, command string) (RunExecutionProposal, error) {
	observed, err := c.proposeClusterObject(ctx, key+"-observe", runID, generation, toolCallID, "kubectl", map[string]any{"command": command})
	if err != nil {
		return RunExecutionProposal{}, err
	}
	if observed.ApprovalID != "" {
		return RunExecutionProposal{}, errors.New("observation unexpectedly returned execution authority")
	}
	for {
		view, err := c.ReadRunExecution(ctx, "observe-result", runID, generation, observed)
		if err != nil {
			return RunExecutionProposal{}, err
		}
		if view.Status == "succeeded" && view.Result != nil {
			var result struct {
				Confirmed     bool   `json:"confirmed"`
				ObservationID string `json:"observationId"`
			}
			if json.Unmarshal(view.Result.Summary, &result) != nil || !result.Confirmed || !workloadidentity.Identifier(result.ObservationID) {
				return RunExecutionProposal{}, errors.New("invalid trusted Pod observation reference")
			}
			return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "kubectl", map[string]any{"command": command, "observationId": result.ObservationID})
		}
		if view.Status == "failed" || view.Status == "canceled" || view.Status == "needs_review" {
			return RunExecutionProposal{}, errors.New("Pod observation was not confirmed")
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return RunExecutionProposal{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) ProposeDeploymentScale(ctx context.Context, key, runID string, generation int64, toolCallID, namespace, name, observationID string, replicas int32) (RunExecutionProposal, error) {
	if !workloadidentity.Identifier(observationID) || replicas < 0 {
		return RunExecutionProposal{}, errors.New("invalid scale observation or replica count")
	}
	return c.proposeClusterObject(ctx, key, runID, generation, toolCallID, "scale_deployment", map[string]any{"namespace": namespace, "name": name, "observationId": observationID, "replicas": replicas})
}

// ProposeKubectlRead 提交 v3 受控只读 kubectl 命令。请求体只包含命令，
// 目标集群、命名空间与有限请求集均由 API 依据会话和命令重新推导并冻结，
// Runtime 不能自报规则、路径或只读结论。
func (c *Client) ProposeKubectlRead(ctx context.Context, key, runID string, generation int64, toolCallID, command string) (RunExecutionProposal, error) {
	var receipt RunExecutionProposal
	if !workloadidentity.Identifier(runID) || !workloadidentity.Identifier(toolCallID) || generation <= 0 || strings.TrimSpace(command) == "" {
		return receipt, errors.New("invalid kubectl read proposal binding")
	}
	body := struct {
		Generation int64  `json:"claimGeneration"`
		ToolCallID string `json:"toolCallId"`
		Spec       struct {
			Name      string         `json:"toolName"`
			Version   string         `json:"toolVersion"`
			Arguments map[string]any `json:"arguments"`
		} `json:"executionSpec"`
	}{Generation: generation, ToolCallID: toolCallID}
	body.Spec.Name, body.Spec.Version = "kubectl", "3"
	body.Spec.Arguments = map[string]any{"command": command}
	code, err := c.post(ctx, runPath(runID, "executions"), key, body, &receipt)
	if err != nil {
		return RunExecutionProposal{}, err
	}
	if code != http.StatusOK || !workloadidentity.Identifier(receipt.ExecutionID) || receipt.SpecDigest == "" || receipt.Status == "" {
		return RunExecutionProposal{}, errors.New("invalid kubectl read proposal receipt")
	}
	if receipt.ApprovalID != "" {
		return RunExecutionProposal{}, errors.New("read-only proposal unexpectedly returned approval binding")
	}
	return receipt, nil
}

func (c *Client) proposeClusterObject(ctx context.Context, key, runID string, generation int64, toolCallID, toolName string, arguments map[string]any) (RunExecutionProposal, error) {
	var receipt RunExecutionProposal
	if !workloadidentity.Identifier(runID) || !workloadidentity.Identifier(toolCallID) || generation <= 0 || arguments["namespace"] == "" || arguments["name"] == "" {
		return receipt, errors.New("invalid cluster object proposal binding")
	}
	body := struct {
		Generation int64  `json:"claimGeneration"`
		ToolCallID string `json:"toolCallId"`
		Spec       struct {
			Name      string         `json:"toolName"`
			Version   string         `json:"toolVersion"`
			Arguments map[string]any `json:"arguments"`
		} `json:"executionSpec"`
	}{Generation: generation, ToolCallID: toolCallID}
	body.Spec.Name, body.Spec.Version = toolName, "1"
	if toolName == "kubectl" {
		body.Spec.Version = "2"
	}
	body.Spec.Arguments = arguments
	code, err := c.post(ctx, runPath(runID, "executions"), key, body, &receipt)
	if err != nil {
		return RunExecutionProposal{}, err
	}
	if code != http.StatusOK || !workloadidentity.Identifier(receipt.ExecutionID) || receipt.SpecDigest == "" || receipt.Status == "" {
		return RunExecutionProposal{}, errors.New("invalid cluster object proposal receipt")
	}
	if toolName == "scale_deployment" && !workloadidentity.Identifier(receipt.ApprovalID) {
		return RunExecutionProposal{}, errors.New("scale proposal missing approval binding")
	}
	return receipt, nil
}

func (c *Client) ReadRunExecution(ctx context.Context, key, runID string, generation int64, proposal RunExecutionProposal) (RunExecutionView, error) {
	var view RunExecutionView
	if !workloadidentity.Identifier(runID) || !workloadidentity.Identifier(proposal.ExecutionID) || generation <= 0 || proposal.SpecDigest == "" {
		return view, errors.New("invalid runtime execution binding")
	}
	query := "claimGeneration=" + strconv.FormatInt(generation, 10)
	code, err := c.requestJSON(ctx, http.MethodGet, runPath(runID, "executions/"+proposal.ExecutionID), query, key, nil, &view)
	if err != nil {
		return RunExecutionView{}, err
	}
	if code != http.StatusOK || view.SpecDigest != proposal.SpecDigest || view.Revision <= 0 || view.Status == "" {
		return RunExecutionView{}, errors.New("runtime execution receipt does not match proposal")
	}
	return view, nil
}

func (c *Client) ClaimRun(ctx context.Context, key, instance string, waitSeconds int) (*RunClaim, error) {
	return c.ClaimRunWithCapability(ctx, key, instance, waitSeconds, "agent.v1")
}

func (c *Client) ClaimRunWithCapability(ctx context.Context, key, instance string, waitSeconds int, capability string) (*RunClaim, error) {
	if !workloadidentity.Identifier(instance) || waitSeconds < 0 || waitSeconds > 20 {
		return nil, errors.New("invalid runtime claim request")
	}
	body := struct {
		WorkerID     string   `json:"workerId"`
		Capabilities []string `json:"capabilities"`
		WaitSeconds  int      `json:"waitSeconds"`
	}{instance, []string{capability}, waitSeconds}
	var claim RunClaim
	status, err := c.post(ctx, "/internal/v1/runs/claims", key, body, &claim)
	if err != nil || status == http.StatusNoContent {
		return nil, err
	}
	if status != http.StatusOK || !workloadidentity.Identifier(claim.RunID) || claim.ClaimGeneration <= 0 ||
		claim.LeaseUntil.IsZero() || claim.Revision <= 0 || !json.Valid(claim.Input) {
		return nil, errors.New("invalid runtime claim receipt")
	}
	return &claim, nil
}

func (c *Client) RenewRun(ctx context.Context, key, runID string, generation int64) (Lease, error) {
	var lease Lease
	if !workloadidentity.Identifier(runID) || generation <= 0 {
		return lease, errors.New("invalid runtime lease binding")
	}
	status, err := c.post(ctx, runPath(runID, "lease"), key, struct {
		Generation int64 `json:"claimGeneration"`
	}{generation}, &lease)
	if err != nil {
		return Lease{}, err
	}
	if status != http.StatusOK || lease.LeaseUntil.IsZero() {
		return Lease{}, errors.New("invalid runtime lease receipt")
	}
	return lease, nil
}

func (c *Client) ReadCheckpoint(ctx context.Context, key, runID string, generation int64) (RunCheckpoint, error) {
	var checkpoint RunCheckpoint
	if !workloadidentity.Identifier(runID) || generation <= 0 {
		return checkpoint, errors.New("invalid runtime checkpoint binding")
	}
	status, err := c.requestJSON(ctx, http.MethodGet, runPath(runID, "checkpoint"), "claimGeneration="+strconv.FormatInt(generation, 10), key, nil, &checkpoint)
	if err != nil {
		return RunCheckpoint{}, err
	}
	if status != http.StatusOK || checkpoint.Cursor < 0 || checkpoint.Revision <= 0 || !json.Valid(checkpoint.State) {
		return RunCheckpoint{}, errors.New("invalid runtime checkpoint receipt")
	}
	return checkpoint, nil
}

// WaitForRunApproval checkpoints a suspended tool call. The returned status
// stays running if the approval was decided before the checkpoint committed.
func (c *Client) WaitForRunApproval(ctx context.Context, key, runID string, generation, expectedCursor int64, state json.RawMessage) (RunCompletion, error) {
	var receipt RunCompletion
	var wait struct {
		ApprovalID string `json:"approvalId"`
	}
	if !workloadidentity.Identifier(runID) || generation <= 0 || expectedCursor < 0 ||
		json.Unmarshal(state, &wait) != nil || !workloadidentity.Identifier(wait.ApprovalID) {
		return receipt, errors.New("invalid runtime approval checkpoint")
	}
	body := struct {
		Generation     int64           `json:"claimGeneration"`
		ExpectedCursor int64           `json:"expectedCursor"`
		State          json.RawMessage `json:"checkpoint"`
		WaitReason     string          `json:"waitReason"`
	}{generation, expectedCursor, state, "approval"}
	code, err := c.requestJSON(ctx, http.MethodPut, runPath(runID, "checkpoint"), "", key, body, &receipt)
	if err != nil {
		return RunCompletion{}, err
	}
	if code != http.StatusOK || receipt.Cursor != expectedCursor+1 || receipt.Revision <= 0 ||
		(receipt.Status != "waiting" && receipt.Status != "running") {
		return RunCompletion{}, errors.New("invalid runtime approval checkpoint receipt")
	}
	return receipt, nil
}

func (c *Client) CompleteRun(ctx context.Context, key, runID string, generation, expectedCursor int64, status, summary string, evidence []string) (RunCompletion, error) {
	var receipt RunCompletion
	if !workloadidentity.Identifier(runID) || generation <= 0 || expectedCursor < 0 {
		return receipt, errors.New("invalid runtime completion binding")
	}
	switch status {
	case "succeeded", "failed", "canceled":
	default:
		return receipt, errors.New("invalid runtime terminal status")
	}
	body := struct {
		Generation     int64    `json:"claimGeneration"`
		ExpectedCursor int64    `json:"expectedCursor"`
		Status         string   `json:"status"`
		Summary        string   `json:"summary"`
		EvidenceRefs   []string `json:"evidenceRefs"`
	}{generation, expectedCursor, status, summary, evidence}
	code, err := c.post(ctx, runPath(runID, "completion"), key, body, &receipt)
	if err != nil {
		return RunCompletion{}, err
	}
	if code != http.StatusOK || receipt.Status != status || receipt.Cursor != expectedCursor || receipt.Revision <= 0 {
		return RunCompletion{}, errors.New("invalid runtime completion receipt")
	}
	return receipt, nil
}

func runPath(id, action string) string { return "/internal/v1/runs/" + id + "/" + action }

func (c *Client) SaveRunState(ctx context.Context, run RunClaim, cursor int64, state json.RawMessage) (int64, error) {
	if !workloadidentity.Identifier(run.RunID) || run.ClaimGeneration <= 0 || cursor < 0 || !json.Valid(state) {
		return 0, errors.New("invalid checkpoint binding")
	}
	var receipt RunCompletion
	body := struct {
		Generation int64           `json:"claimGeneration"`
		Cursor     int64           `json:"expectedCursor"`
		State      json.RawMessage `json:"checkpoint"`
	}{run.ClaimGeneration, cursor, state}
	code, err := c.requestJSON(ctx, http.MethodPut, runPath(run.RunID, "checkpoint"), "", rand.Text(), body, &receipt)
	if err != nil {
		return 0, err
	}
	if code != 200 || receipt.Status != "running" || receipt.Cursor != cursor+1 {
		return 0, errors.New("invalid checkpoint receipt")
	}
	return receipt.Cursor, nil
}

func (c *Client) ProposeSecret(ctx context.Context, key, run string, generation int64, call, tool string, q secretread.Query) (RunExecutionProposal, error) {
	return c.proposeClusterObject(ctx, key, run, generation, call, tool, map[string]any{"secret": q})
}
func (c *Client) SecretConsumer(ctx context.Context, run string, generation int64, execution, public string, consume bool) (secretread.Delivery, error) {
	action := "secret-consumer"
	if consume {
		action = "secret-delivery"
	}
	var delivery secretread.Delivery
	code, err := c.post(ctx, runPath(run, action), rand.Text(), map[string]any{"claimGeneration": generation, "executionId": execution, "publicKey": public}, &delivery)
	if err != nil {
		return delivery, err
	}
	if code != 200 {
		return delivery, errors.New("temporary delivery unavailable")
	}
	return delivery, nil
}
