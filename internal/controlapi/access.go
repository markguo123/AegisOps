package controlapi

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
)

func (h *Handler) authorizeTarget(w http.ResponseWriter, r *http.Request, leaseID string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "目标授权服务尚未就绪")
		return
	}
	var input executioncontrol.TargetRequest
	if !decode(w, r, &input) {
		return
	}
	if !token(input.ExecutionID) || input.Generation <= 0 || input.SpecDigest == "" || !token(input.ClusterID) || input.Resource == "" || input.Verb == "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "目标访问参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	decision, err := h.control.AuthorizeTarget(ctx, leaseID, input)
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "当前目标访问未通过授权复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	reply(w, r, 200, decision, nil)
}

func (h *Handler) admitTargetDispatch(w http.ResponseWriter, r *http.Request, identity Identity, leaseID string) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "目标授权服务尚未就绪")
		return
	}
	var input executioncontrol.DispatchAdmission
	if !decode(w, r, &input) {
		return
	}
	digest, err := hex.DecodeString(input.BodyDigest)
	if err != nil || len(digest) != 32 || !token(input.PermitID) || !token(input.DispatchID) || !token(input.ExecutionID) || input.Generation <= 0 || input.SpecDigest == "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "派发参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	decision, err := h.control.AdmitTargetDispatch(ctx, leaseID, holderID(identity), input)
	if err != nil {
		if errors.Is(err, executioncontrol.ErrAccessDenied) {
			fail(w, r, 403, "PERMISSION_DENIED", "派发未通过授权复核")
		} else {
			storeFailure(w, r, err)
		}
		return
	}
	reply(w, r, 200, decision, nil)
}
