package agentruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"k8s.io/apimachinery/pkg/util/validation"
)

type deploymentState struct {
	Exec       bool                                `json:"exec,omitempty"`
	Command    string                              `json:"command,omitempty"`
	Namespace  string                              `json:"namespace"`
	Name       string                              `json:"name"`
	Replicas   *int32                              `json:"replicas,omitempty"`
	ApprovalID string                              `json:"approvalId,omitempty"`
	Write      *controlclient.RunExecutionProposal `json:"write,omitempty"`
}

type namedTarget struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func validNamedTarget(namespace, name string) bool {
	return len(validation.IsDNS1123Label(namespace)) == 0 && len(validation.IsDNS1123Subdomain(name)) == 0
}

func decodeObjectArguments(raw json.RawMessage, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("unexpected data after tool arguments")
	}
	return nil
}

// resumeLegacyDeployment only reconciles the execution referenced by an old
// checkpoint. It cannot ask a model to select a tool or create another proposal.
func (e *GeneralEngine) resumeLegacyDeployment(ctx context.Context, run controlclient.RunClaim, checkpoint controlclient.RunCheckpoint) (string, Result, error) {
	progress := Result{Cursor: checkpoint.Cursor}
	var state deploymentState
	if checkpoint.Cursor <= 0 || json.Unmarshal(checkpoint.State, &state) != nil {
		return "", progress, errors.New("invalid legacy deployment checkpoint")
	}
	if state.Write == nil {
		return "旧工具检查点缺少可核对的原执行引用，已失效。请明确重新发起本次查询或操作。", progress, nil
	}
	if state.Write.ExecutionID == "" || state.Write.SpecDigest == "" || state.ApprovalID == "" || state.ApprovalID != state.Write.ApprovalID ||
		(!state.Exec && state.Command == "" && (!validNamedTarget(state.Namespace, state.Name) || state.Replicas == nil)) {
		return "", progress, errors.New("invalid legacy execution reference")
	}
	view, err := e.waitExecution(ctx, run, *state.Write)
	if err != nil {
		return "", progress, err
	}
	if state.Exec || state.Command != "" {
		if view.Status == "canceled" {
			return "本次容器命令已取消或旧批准已失效，未重新派发。需要执行时请重新发起。", progress, nil
		}
		if view.Result == nil {
			return fmt.Sprintf("容器命令执行状态 %s。", view.Status), progress, nil
		}
		return fmt.Sprintf("容器命令执行状态 %s，回执 %s。", view.Status, view.Result.Summary), progress, nil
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
