package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func (s *Server) handleClusterDelegation(w http.ResponseWriter, r *http.Request) {
	actor := UserFrom(r.Context())
	if actor == nil {
		writeError(w, r, http.StatusUnauthorized, codeUnauthorized, "authentication required")
		return
	}
	svc, ok := s.authzSvc.(interface {
		DelegationBinding(context.Context, string, string) (store.ClusterRoleBinding, error)
		ListDelegatedGrants(context.Context, string, string) ([]store.ClusterDelegation, error)
		Delegate(context.Context, string, string, authz.DelegateRequest) (store.ClusterDelegation, error)
		RevokeDelegatedGrant(context.Context, string, string, string) error
	})
	if !ok {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "cluster delegation is unavailable")
		return
	}
	cluster := r.PathValue("id")
	binding, err := svc.DelegationBinding(r.Context(), actor.ID, cluster)
	if err != nil {
		writeDelegationError(w, r, err)
		return
	}
	if r.Method == http.MethodGet {
		items, err := svc.ListDelegatedGrants(r.Context(), actor.ID, cluster)
		if err != nil {
			writeDelegationError(w, r, err)
			return
		}
		writeOK(w, r, http.StatusOK, struct {
			Binding store.ClusterRoleBinding  `json:"binding"`
			Items   []store.ClusterDelegation `json:"items"`
		}{binding, items})
		return
	}
	if r.Method == http.MethodDelete {
		if !s.auditPolicy(w, r, "grant.delegate.revoke") {
			return
		}
		if err = svc.RevokeDelegatedGrant(r.Context(), actor.ID, cluster, r.PathValue("grantId")); err != nil {
			writeDelegationError(w, r, err)
			return
		}
		writeOK(w, r, http.StatusOK, map[string]bool{"revoked": true})
		return
	}
	var req authz.DelegateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUserBody))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "委派请求无效")
		return
	}
	if !s.auditPolicy(w, r, "grant.delegate.create") {
		return
	}
	grant, err := svc.Delegate(r.Context(), actor.ID, cluster, req)
	if err != nil {
		writeDelegationError(w, r, err)
		return
	}
	writeOK(w, r, http.StatusCreated, grant)
}

func writeDelegationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrDelegationDenied), errors.Is(err, store.ErrNotFound):
		writeError(w, r, http.StatusForbidden, "DELEGATION_OUT_OF_SCOPE", "当前绑定不允许此委派，或目标账号不可委派")
	case errors.Is(err, authz.ErrInvalid):
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "委派范围、动作、有效期或原因无效")
	default:
		writeError(w, r, http.StatusInternalServerError, codeInternal, "委派操作失败")
	}
}
