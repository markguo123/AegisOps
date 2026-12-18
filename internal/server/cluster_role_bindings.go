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

func (s *Server) handleClusterRoleBindings(w http.ResponseWriter, r *http.Request) {
	actor := UserFrom(r.Context())
	if actor == nil || !serverRoleIsAdmin(RoleFrom(r.Context())) {
		writeError(w, r, http.StatusForbidden, codeForbidden, "只有平台管理员可管理集群管理员绑定")
		return
	}
	svc, ok := s.authzSvc.(interface {
		ClusterRoleBindings(context.Context, string) (authz.ClusterRoleBindings, error)
		ChangeClusterRoleBindings(context.Context, string, string, authz.ClusterRoleBindingChange) error
	})
	if !ok {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "cluster role bindings are unavailable")
		return
	}
	id := r.PathValue("id")
	if r.Method == http.MethodPut {
		var req authz.ClusterRoleBindingChange
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUserBody))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF {
			writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "集群角色绑定请求无效")
			return
		}
		if err := svc.ChangeClusterRoleBindings(r.Context(), id, actor.ID, req); err != nil {
			writeClusterRoleBindingError(w, r, err)
			return
		}
		writeOK(w, r, http.StatusOK, map[string]int64{"revision": *req.ExpectedRevision + 1})
		return
	}
	result, err := svc.ClusterRoleBindings(r.Context(), id)
	if err != nil {
		writeClusterRoleBindingError(w, r, err)
		return
	}
	writeOK(w, r, http.StatusOK, result)
}

func writeClusterRoleBindingError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrConcurrentUpdate):
		writeError(w, r, http.StatusConflict, codeConflict, "绑定已变更，请刷新")
	case errors.Is(err, store.ErrInvalidClusterRoleBinding):
		writeError(w, r, http.StatusForbidden, codeForbidden, "不能为该用户调整集群管理员绑定")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, r, http.StatusNotFound, codeNotFound, "用户或集群不存在")
	case errors.Is(err, authz.ErrInvalid):
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, err.Error())
	default:
		writeError(w, r, http.StatusInternalServerError, codeInternal, "集群角色绑定操作失败")
	}
}
