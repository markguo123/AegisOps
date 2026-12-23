package controlapi

import (
	"context"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"net/http"
	"time"
)

func (h *Handler) consumePermit(w http.ResponseWriter, r *http.Request, identity Identity, permitID string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行控制服务尚未就绪")
		return
	}
	var input struct {
		ExecutionID string `json:"executionId"`
		Generation  int64  `json:"claimGeneration"`
		Digest      string `json:"specDigest"`
		DispatchID  string `json:"dispatchId"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !token(input.ExecutionID) || input.Generation <= 0 || input.Digest == "" || !token(input.DispatchID) {
		fail(w, r, 400, "INVALID_ARGUMENT", "启动许可消费参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	receipt, err := h.control.ConsumePermit(ctx, requestKey(r, identity, input), holderID(identity), executorFor(identity.Role), input.ExecutionID, input.Generation, input.Digest, permitID, input.DispatchID, identity.Role == "gateway")
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "当前执行未通过权限复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	if receipt.Permit == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "启动许可回执不可用")
		return
	}
	reply(w, r, 200, map[string]any{"permitId": receipt.Permit.PermitID, "dispatchId": receipt.Permit.DispatchID, "consumedAt": receipt.Permit.ConsumedAt.Time}, nil)
}
func (h *Handler) recordStarted(w http.ResponseWriter, r *http.Request, identity Identity, executionID string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行控制服务尚未就绪")
		return
	}
	var input struct {
		Generation int64  `json:"claimGeneration"`
		PermitID   string `json:"permitId"`
		DispatchID string `json:"dispatchId"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Generation <= 0 || !token(input.PermitID) || !token(input.DispatchID) {
		fail(w, r, 400, "INVALID_ARGUMENT", "启动回执参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	receipt, err := h.control.RecordStarted(ctx, requestKey(r, identity, input), holderID(identity), executorFor(identity.Role), executionID, input.Generation, input.PermitID, input.DispatchID)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "当前执行未通过权限复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	reply(w, r, 200, map[string]any{"status": receipt.Status, "revision": receipt.Revision}, nil)
}

func (h *Handler) issuePermit(w http.ResponseWriter, r *http.Request, identity Identity, id string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行控制服务尚未就绪")
		return
	}
	var input struct {
		Generation int64  `json:"claimGeneration"`
		Digest     string `json:"specDigest"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Generation <= 0 || input.Digest == "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "执行代次或摘要无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	receipt, err := h.control.IssueStartPermit(ctx, requestKey(r, identity, input), holderID(identity), executorFor(identity.Role), id, input.Generation, input.Digest)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "当前执行未通过启动复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	permit := receipt.Permit
	if permit == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "启动许可回执不可用")
		return
	}
	reply(w, r, 200, struct {
		PermitID       string    `json:"permitId"`
		ExpiresAt      time.Time `json:"expiresAt"`
		TargetLeaseRef string    `json:"targetLeaseRef"`
	}{permit.PermitID, permit.ExpiresAt, permit.TargetLeaseRef}, nil)
}
