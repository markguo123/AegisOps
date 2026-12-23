package executioncontrol

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// A revoked operation still needs to report its outcome. Submission authenticates
// the current executor/fence; it does not grant any further target access.
func (s *Service) RecordResult(ctx context.Context, key store.ExecutionRequestKey, holder, executorType, id string, generation int64, input store.ExecutionResult) (*store.ControlAPIReceipt, error) {
	claim, err := s.Store.GetCanonicalExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	if claim.Fence.WorkerID != holder || claim.ExecutorType != executorType || claim.Fence.Generation != generation {
		return nil, store.ErrExecutionClaimConflict
	}
	input.Summary = store.RedactJSONPayload(input.Summary)
	return s.Store.SubmitExecutionResultRequest(ctx, key, claim.Fence, input)
}
