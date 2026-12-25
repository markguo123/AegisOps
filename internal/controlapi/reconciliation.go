package controlapi

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"time"
)

func (h *Handler) reconcile(w http.ResponseWriter, r *http.Request, identity Identity, id string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行控制服务尚未就绪")
		return
	}
	var input struct {
		Generation   int64                          `json:"claimGeneration"`
		DispatchID   string                         `json:"dispatchId"`
		Observations []store.ExecutionObservation   `json:"observations"`
		EvidenceRefs []string                       `json:"evidenceRefs"`
		Conclusion   store.ReconciliationConclusion `json:"conclusion"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Generation <= 0 || !token(input.DispatchID) || len(input.Observations) == 0 {
		fail(w, r, 400, "INVALID_ARGUMENT", "核对参数无效")
		return
	}
	for _, ref := range input.EvidenceRefs {
		if !token(ref) {
			fail(w, r, 400, "INVALID_ARGUMENT", "证据引用无效")
			return
		}
	}
	for _, observation := range input.Observations {
		if !token(observation.Source) || observation.ObservedAt.IsZero() || observation.ObservedAt.After(time.Now().Add(5*time.Second)) {
			fail(w, r, 400, "INVALID_ARGUMENT", "观测引用或时间无效")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	claim, err := h.control.Store.GetCanonicalExecution(ctx, id)
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	if claim.Fence.WorkerID != holderID(identity) || claim.ExecutorType != executorFor(identity.Role) || claim.Fence.Generation != input.Generation {
		storeFailure(w, r, store.ErrExecutionClaimConflict)
		return
	}
	receipt, err := h.control.Store.SubmitReconciliationRequest(ctx, requestKey(r, identity, input), claim.Fence, input.DispatchID, input.Observations, input.EvidenceRefs, input.Conclusion)
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	reply(w, r, 200, map[string]any{"status": receipt.Status, "revision": receipt.Revision}, nil)
}
