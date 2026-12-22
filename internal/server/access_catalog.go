package server

import (
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"io"
	"net/http"
	"strconv"
)

func (s *Server) WithAccessCatalog(svc *service.AccessCatalog) *Server {
	s.accessCatalog = svc
	return s
}

func (s *Server) handleAccessCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && !s.allowSelfServiceWrite(w, r) {
		return
	}
	if r.URL.Path == "/api/v1/access-catalog" && s.selfServiceDisabled {
		writeOK(w, r, 200, []store.PublicCatalogEntry{})
		return
	}
	if s.accessCatalog == nil {
		writeError(w, r, 501, codeInternal, "目录服务未配置")
		return
	}
	if r.URL.Path == "/api/v1/access-catalog" {
		offset, limit := 0, 20
		var err error
		if v := r.URL.Query().Get("offset"); v != "" {
			offset, err = strconv.Atoi(v)
			if err != nil {
				writeError(w, r, 400, codeInvalidArgument, "分页参数无效")
				return
			}
		}
		if v := r.URL.Query().Get("limit"); v != "" {
			limit, err = strconv.Atoi(v)
			if err != nil {
				writeError(w, r, 400, codeInvalidArgument, "分页参数无效")
				return
			}
		}
		items, err := s.accessCatalog.List(r.Context(), r.URL.Query().Get("q"), offset, limit)
		if err != nil {
			writeCatalogError(w, r, err)
			return
		}
		writeOK(w, r, 200, items)
		return
	}
	actor := UserFrom(r.Context())
	if actor == nil || !serverRoleIsAdmin(RoleFrom(r.Context())) {
		writeError(w, r, 403, codeForbidden, "只有平台管理员可配置申请目录")
		return
	}
	if r.Method == http.MethodGet {
		c, err := s.accessCatalog.Configuration(r.Context(), r.PathValue("id"))
		if err != nil {
			writeCatalogError(w, r, err)
			return
		}
		writeOK(w, r, 200, c)
		return
	}
	var req struct {
		ExpectedVersion *int64 `json:"expectedVersion"`
		Enabled         bool   `json:"enabled"`
		Name            string `json:"name"`
		Environment     string `json:"environment"`
		Purpose         string `json:"purpose"`
		Instructions    string `json:"instructions"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF || req.ExpectedVersion == nil {
		writeError(w, r, 400, codeInvalidArgument, "目录配置或版本无效")
		return
	}
	c, err := s.accessCatalog.Configure(r.Context(), r.PathValue("id"), actor.ID, *req.ExpectedVersion, store.CatalogConfiguration{Enabled: req.Enabled, PublicCatalogEntry: store.PublicCatalogEntry{Name: req.Name, Environment: req.Environment, Purpose: req.Purpose, Instructions: req.Instructions}})
	if err != nil {
		writeCatalogError(w, r, err)
		return
	}
	writeOK(w, r, 200, c)
}

func writeCatalogError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrCatalogForbidden):
		writeError(w, r, 403, codeForbidden, "当前身份无目录配置资格")
	case errors.Is(err, store.ErrInvalidCatalog):
		writeError(w, r, 400, codeInvalidArgument, "目录配置或查询参数无效")
	case errors.Is(err, store.ErrConcurrentUpdate):
		writeError(w, r, 409, codeConflict, "目录已变更，请刷新后重试")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, r, 404, codeNotFound, "目录目标不存在")
	default:
		writeError(w, r, 500, codeInternal, "目录操作失败")
	}
}
