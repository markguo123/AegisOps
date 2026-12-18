package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

const maxUserBody = 1 << 20

// handleListUsers GET /api/v1/users：用户管理列表（PasswordHash 由模型 json:"-" 遮挡，永不回读）。
func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "auth is not configured")
		return
	}
	if r.URL.RawQuery != "" {
		s.handleUserSearch(w, r)
		return
	}
	list, err := s.auth.ListUsers(r.Context())
	if err != nil {
		slog.Warn("server: 用户列表读取失败", "error", err)
		writeError(w, r, http.StatusInternalServerError, codeInternal, "list users failed")
		return
	}
	writeOK(w, r, http.StatusOK, list)
}

func (s *Server) handleUserSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.UserSearch{Page: 1, PageSize: 20, Terms: strings.Fields(q.Get("q")),
		Username: strings.TrimSpace(q.Get("username")), RoleKeyword: strings.TrimSpace(q.Get("roleKeyword")), Status: q.Get("status")}
	invalid := func() { writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "用户查询条件无效") }
	for key := range q {
		switch key {
		case "source", "page", "pageSize", "q", "username", "roleKeyword", "roles", "status":
		default:
			invalid()
			return
		}
	}
	for _, key := range []string{"q", "username", "roleKeyword"} {
		if utf8.RuneCountInString(q.Get(key)) > 128 {
			invalid()
			return
		}
	}
	filter.Source = q.Get("source")
	switch filter.Source {
	case "", "oidc", "portal", "local", "local+oidc":
	default:
		invalid()
		return
	}
	if len(filter.Terms) > 8 || (filter.Status != "" && filter.Status != "active" && filter.Status != "disabled") {
		invalid()
		return
	}
	for key, dest := range map[string]*int{"page": &filter.Page, "pageSize": &filter.PageSize} {
		if q.Has(key) {
			n, err := strconv.Atoi(q.Get(key))
			if err != nil || n < 1 || n > 1000000 {
				invalid()
				return
			}
			*dest = n
		}
	}
	if filter.PageSize != 20 && filter.PageSize != 50 && filter.PageSize != 100 {
		invalid()
		return
	}
	if q.Get("roles") != "" {
		for _, role := range strings.Split(q.Get("roles"), ",") {
			if role != "admin" && role != "user" && role != "cluster_admin" {
				invalid()
				return
			}
			filter.Roles = append(filter.Roles, role)
		}
	}
	search, ok := s.auth.(interface {
		SearchUsers(context.Context, store.UserSearch) (store.UserPage, error)
	})
	if !ok {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "user search is unavailable")
		return
	}
	result, err := search.SearchUsers(r.Context(), filter)
	if err != nil {
		slog.Error("search users", "error", err)
		writeError(w, r, http.StatusInternalServerError, codeInternal, "用户查询失败")
		return
	}
	writeOK(w, r, http.StatusOK, result)
}

// handleCreateUser POST /api/v1/users：创建用户（密码 argon2id 哈希落库）。
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "auth is not configured")
		return
	}
	var req struct {
		auth.CreateUserRequest
		Change *authz.ClusterRoleBindingChange `json:"clusterBindings"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUserBody)).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "invalid body: "+err.Error())
		return
	}
	if req.Change == nil && strings.HasPrefix(r.URL.Path, "/api/v1/accounts-with-bindings") {
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "缺少集群绑定变更")
		return
	}
	if req.Change != nil {
		actor := UserFrom(r.Context())
		if actor == nil || !serverRoleIsAdmin(RoleFrom(r.Context())) || actor.ID == "" {
			writeError(w, r, 403, codeForbidden, "禁止修改集群角色")
			return
		}
		b, err := s.prepareAccountBindings(r.Context(), "", actor.ID, req.Change)
		if err != nil {
			writeClusterRoleBindingError(w, r, err)
			return
		}
		req.Bindings = b
	}
	u, err := s.auth.CreateUser(r.Context(), req.CreateUserRequest)
	if err != nil {
		writeUserError(w, r, err)
		return
	}
	if req.Change != nil {
		authz.InvalidateAuthorization()
	}
	writeOK(w, r, http.StatusCreated, u)
}

// handleUpdateUser PATCH /api/v1/users/{id}：部分更新（displayName/password/roleId/status）。
// 额外保守保护：禁止把当前登录用户自己停用或降级（防止误操作把自己锁死）。
func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "auth is not configured")
		return
	}
	var req struct {
		auth.UpdateUserRequest
		Change *authz.ClusterRoleBindingChange `json:"clusterBindings"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxUserBody)).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "invalid body: "+err.Error())
		return
	}
	id := r.PathValue("id")
	if cur := UserFrom(r.Context()); cur != nil && cur.ID == id {
		if req.Status != nil && *req.Status == "disabled" {
			writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "cannot disable the current user")
			return
		}
		if req.RoleID != nil {
			role := RoleFrom(r.Context())
			if role == nil || *req.RoleID != role.ID {
				writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "cannot change own role")
				return
			}
		}
	}
	if req.Change == nil && strings.HasPrefix(r.URL.Path, "/api/v1/accounts-with-bindings") {
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "缺少集群绑定变更")
		return
	}
	if req.Change != nil {
		actor := UserFrom(r.Context())
		if actor == nil || !serverRoleIsAdmin(RoleFrom(r.Context())) || actor.ID == id {
			writeError(w, r, 403, codeForbidden, "禁止修改集群角色")
			return
		}
		b, err := s.prepareAccountBindings(r.Context(), id, actor.ID, req.Change)
		if err != nil {
			writeClusterRoleBindingError(w, r, err)
			return
		}
		req.Bindings = b
	}
	u, err := s.auth.UpdateUser(r.Context(), id, req.UpdateUserRequest)
	if err != nil {
		writeUserError(w, r, err)
		return
	}
	if req.Change != nil || req.RoleID != nil || req.Status != nil {
		authz.InvalidateAuthorization()
	}
	writeOK(w, r, http.StatusOK, u)
}

// handleDeleteUser DELETE /api/v1/users/{id}：删除非内置 admin 用户。
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "auth is not configured")
		return
	}
	id := r.PathValue("id")
	if cur := UserFrom(r.Context()); cur != nil && cur.ID == id {
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "cannot delete the current user")
		return
	}
	if err := s.auth.DeleteUser(r.Context(), id); err != nil {
		writeUserError(w, r, err)
		return
	}
	writeOK(w, r, http.StatusOK, map[string]string{"deleted": "ok"})
}

// handleListRoles GET /api/v1/roles：角色及其权限（管理端只读视图）。
func (s *Server) handleListRoles(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "auth is not configured")
		return
	}
	list, err := s.auth.ListRoles(r.Context())
	if err != nil {
		slog.Warn("server: 角色列表读取失败", "error", err)
		writeError(w, r, http.StatusInternalServerError, codeInternal, "list roles failed")
		return
	}
	writeOK(w, r, http.StatusOK, list)
}

// writeUserError 把用户管理服务错误映射为统一错误信封。
func writeUserError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidClusterRoleBinding), errors.Is(err, store.ErrNotFound):
		writeClusterRoleBindingError(w, r, err)
	case errors.Is(err, auth.ErrInvalidUser), errors.Is(err, auth.ErrRoleNotFound):
		writeError(w, r, http.StatusBadRequest, codeInvalidArgument, err.Error())
	case errors.Is(err, auth.ErrUserExists), errors.Is(err, store.ErrConcurrentUpdate):
		writeError(w, r, http.StatusConflict, codeConflict, err.Error())
	case errors.Is(err, auth.ErrUserNotFound):
		writeError(w, r, http.StatusNotFound, codeNotFound, err.Error())
	case errors.Is(err, store.ErrBuiltinUser):
		writeError(w, r, http.StatusForbidden, "BUILTIN_ACCOUNT_PROTECTED", "内置管理员账号受保护")
	case errors.Is(err, auth.ErrProtectedUser):
		writeError(w, r, http.StatusForbidden, codeForbidden, err.Error())
	default:
		slog.Warn("server: 用户管理操作失败", "error", err)
		writeError(w, r, http.StatusInternalServerError, codeInternal, "user operation failed")
	}
}

// compile-time interface check：认证服务需满足用户管理接口。
var _ userAdminService = (*auth.Service)(nil)

// userAdminService 是 /users /roles 端点依赖的最小接口（auth.Service 满足）。
type userAdminService interface {
	ListUsers(ctx context.Context) ([]*store.User, error)
	CreateUser(ctx context.Context, req auth.CreateUserRequest) (*store.User, error)
	UpdateUser(ctx context.Context, id string, req auth.UpdateUserRequest) (*store.User, error)
	DeleteUser(ctx context.Context, id string) error
	ListRoles(ctx context.Context) ([]*store.Role, error)
}

func (s *Server) prepareAccountBindings(ctx context.Context, id, actor string, c *authz.ClusterRoleBindingChange) (*store.UserBindings, error) {
	var current authz.ClusterRoleBindings
	if id != "" {
		svc, ok := s.authzSvc.(interface {
			ClusterRoleBindings(context.Context, string) (authz.ClusterRoleBindings, error)
		})
		if !ok {
			return nil, store.ErrInvalidClusterRoleBinding
		}
		var err error
		current, err = svc.ClusterRoleBindings(ctx, id)
		if err != nil {
			return nil, err
		}
	}
	if err := authz.PrepareClusterBindings(current, c); err != nil {
		return nil, err
	}
	return &store.UserBindings{ActorID: actor, Revision: *c.ExpectedRevision, Upsert: c.Upsert, Remove: c.RemoveIDs}, nil
}
