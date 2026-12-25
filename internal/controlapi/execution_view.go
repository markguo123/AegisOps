package controlapi

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (h *Handler) executionView(w http.ResponseWriter, r *http.Request, identity Identity) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行控制服务尚未就绪")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/")
	query, err := url.ParseQuery(r.URL.RawQuery)
	generation, numberErr := strconv.ParseInt(query.Get("claimGeneration"), 10, 64)
	if !token(id) || !token(r.Header.Get("X-Request-ID")) || r.URL.EscapedPath() != r.URL.Path || err != nil || numberErr != nil || generation <= 0 || len(query) != 1 || len(query["claimGeneration"]) != 1 {
		fail(w, r, 400, "INVALID_ARGUMENT", "执行读取参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	claim, err := h.control.Store.GetCanonicalExecution(ctx, id)
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	if claim.ExecutorType != executorFor(identity.Role) {
		storeFailure(w, r, store.ErrExecutionClaimConflict)
		return
	}
	view, err := h.control.Store.GetExecutionView(ctx, store.ExecutionFence{ExecutionID: id, WorkerID: holderID(identity), Generation: generation})
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	reply(w, r, 200, view, nil)
}
