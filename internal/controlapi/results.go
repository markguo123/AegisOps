package controlapi

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"time"
)

func (h *Handler) recordResult(w http.ResponseWriter, r *http.Request, identity Identity, id string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行控制服务尚未就绪")
		return
	}
	var input struct {
		Generation   int64           `json:"claimGeneration"`
		ResultID     string          `json:"resultId"`
		Status       string          `json:"status"`
		Summary      json.RawMessage `json:"summary"`
		EvidenceRefs []string        `json:"evidenceRefs"`
		OutputRef    string          `json:"outputRef,omitempty"`
	}
	if !decodeLimit(w, r, &input, 512<<10) {
		return
	}
	if input.Generation <= 0 || !token(input.ResultID) || !json.Valid(input.Summary) || input.OutputRef != "" && !token(input.OutputRef) {
		fail(w, r, 400, "INVALID_ARGUMENT", "执行结果参数无效")
		return
	}
	for _, ref := range input.EvidenceRefs {
		if !token(ref) {
			fail(w, r, 400, "INVALID_ARGUMENT", "证据引用无效")
			return
		}
	}
	if input.EvidenceRefs == nil {
		input.EvidenceRefs = []string{}
	}
	refs, _ := json.Marshal(input.EvidenceRefs)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	receipt, err := h.control.RecordResult(ctx, requestKey(r, identity, input), holderID(identity), executorFor(identity.Role), id, input.Generation, store.ExecutionResult{ResultID: input.ResultID, Status: input.Status, Summary: string(input.Summary), EvidenceRefs: string(refs), OutputRef: input.OutputRef})
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	reply(w, r, 200, map[string]any{"status": receipt.Status, "revision": receipt.Revision}, nil)
}
