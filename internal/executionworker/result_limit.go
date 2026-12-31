package executionworker

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func resultEnvelope(fence store.ExecutionFence, result store.ExecutionResult) (controlclient.Result, error) {
	var refs []string
	err := json.Unmarshal([]byte(result.EvidenceRefs), &refs)
	return controlclient.Result{Generation: fence.Generation, ID: result.ResultID, Status: result.Status, Summary: json.RawMessage(result.Summary), EvidenceRefs: refs, OutputRef: result.OutputRef}, err
}

func (w *Worker) boundResult(ctx context.Context, fence store.ExecutionFence, result store.ExecutionResult) store.ExecutionResult {
	wire, err := resultEnvelope(fence, result)
	if err == nil && controlclient.ValidateResultSize(wire) == nil {
		return result
	}
	// The operation has already run. Upload only its safe receipt and replace
	// oversized display data with an explicit limit result; never redispatch.
	if w.config.UploadOutput != nil && result.OutputRef == "" {
		result.OutputRef, _ = w.config.UploadOutput(ctx, fence, store.RedactJSONPayload(result.Summary))
	}
	limited := tools.ResultErrorWithCode("OUTPUT_LIMIT", "执行回执超过输出预算；请缩小查询范围。原操作不会重新派发，未确认的操作仍需核对。")
	var original struct {
		DispatchID string `json:"dispatchId"`
		Confirmed  bool   `json:"confirmed"`
		ExitCode   *int   `json:"exitCode"`
	}
	_ = json.Unmarshal([]byte(result.Summary), &original)
	if len(original.DispatchID) > 128 {
		original.DispatchID = ""
	}
	summary, _ := json.Marshal(map[string]any{"dispatchId": original.DispatchID, "confirmed": original.Confirmed, "exitCode": original.ExitCode, "goalVerification": NotVerified, "resourceResult": limited, "outputTruncated": true, "outputNote": "完整回执未在消息中展示；如有输出引用，可在授权后查看。"})
	result.Summary, result.EvidenceRefs = string(summary), "[]"
	if result.Status != "needs_review" {
		result.Status = "failed"
	}
	return result
}

func retryableResult(err error) bool {
	if errors.Is(err, controlclient.ErrResultOutputLimit) {
		return false
	}
	var failure *controlclient.APIError
	return !errors.As(err, &failure) || failure.Retryable
}
