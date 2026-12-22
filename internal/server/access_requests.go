package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func (s *Server) WithAccessRequests(svc *service.AccessRequests) *Server {
	s.accessRequests = svc
	return s
}

func (s *Server) WithSelfServiceEnabled(enabled bool) *Server {
	s.selfServiceDisabled = !enabled
	return s
}
func (s *Server) allowSelfServiceWrite(w http.ResponseWriter, r *http.Request) bool {
	if s.selfServiceDisabled {
		writeError(w, r, 403, codeForbidden, "自助申请入口当前关闭，历史记录和既有授权保留")
		return false
	}
	return true
}

func decodeAccessRequest(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil || d.Decode(new(any)) != io.EOF {
		writeError(w, r, 400, codeInvalidArgument, "申请内容无效，请检查字段和长度")
		return false
	}
	return true
}

func (s *Server) handleAccessRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !s.allowSelfServiceWrite(w, r) {
		return
	}
	u := UserFrom(r.Context())
	if u == nil {
		writeError(w, r, 401, codeUnauthorized, "请先登录")
		return
	}
	if s.accessRequests == nil {
		writeError(w, r, 501, codeInternal, "权限申请服务未配置")
		return
	}
	if r.URL.Path == "/api/v1/me/access-notifications" {
		data, err := s.accessRequests.Notifications(r.Context(), u.ID)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, data)
		return
	}
	if r.URL.Path == "/api/v1/me/capabilities" {
		writeOK(w, r, 200, map[string]any{"requestsEnabled": !s.selfServiceDisabled, "canApply": !s.selfServiceDisabled && !serverRoleIsAdmin(RoleFrom(r.Context())), "canConfigureCatalog": !s.selfServiceDisabled && serverRoleIsAdmin(RoleFrom(r.Context())), "defaultDurationDays": 7, "maxDurationDays": 30, "requestCapabilities": []string{"diagnose", "operate", "exec"}})
		return
	}
	if r.URL.Path == "/api/v1/me/access" {
		data, err := s.accessRequests.MyAccess(r.Context(), u.ID)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, data)
		return
	}
	if r.URL.Path == "/api/v1/access-requests" && r.Method == http.MethodPost {
		var in store.AccessRequestInput
		if !decodeAccessRequest(w, r, &in) {
			return
		}
		data, err := s.accessRequests.Submit(r.Context(), u.ID, r.Header.Get("Idempotency-Key"), in)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, data)
		return
	}
	if r.Method == http.MethodPost {
		var a store.AccessRequestAction
		if !decodeAccessRequest(w, r, &a) {
			return
		}
		data, err := s.accessRequests.Act(r.Context(), u.ID, r.PathValue("id"), a)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, data)
		return
	}
	if id := r.PathValue("id"); id != "" {
		data, err := s.accessRequests.Get(r.Context(), u.ID, id)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, data)
		return
	}
	offset, limit := 0, 20
	var err error
	if v := r.URL.Query().Get("offset"); v != "" {
		offset, err = strconv.Atoi(v)
		if err != nil {
			writeAccessRequestError(w, r, store.ErrInvalidAccessRequest)
			return
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		limit, err = strconv.Atoi(v)
		if err != nil {
			writeAccessRequestError(w, r, store.ErrInvalidAccessRequest)
			return
		}
	}
	data, err := s.accessRequests.List(r.Context(), u.ID, offset, limit)
	if err != nil {
		writeAccessRequestError(w, r, err)
		return
	}
	writeOK(w, r, 200, data)
}

func (s *Server) handleAccessReview(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !s.allowSelfServiceWrite(w, r) {
		return
	}
	u := UserFrom(r.Context())
	if u == nil {
		writeError(w, r, 401, codeUnauthorized, "请先登录")
		return
	}
	if s.accessRequests == nil {
		writeError(w, r, 501, codeInternal, "权限申请服务未配置")
		return
	}
	if r.Method == http.MethodPost {
		var d store.RequestDecision
		if !decodeAccessRequest(w, r, &d) {
			return
		}
		result, err := s.accessRequests.Decide(r.Context(), u.ID, r.PathValue("id"), r.Header.Get("Idempotency-Key"), d)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, result)
		return
	}
	if id := r.PathValue("id"); id != "" {
		result, err := s.accessRequests.Review(r.Context(), u.ID, id)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, result)
		return
	}
	offset, limit := 0, 20
	var err error
	if v := r.URL.Query().Get("offset"); v != "" {
		offset, err = strconv.Atoi(v)
		if err != nil {
			writeAccessRequestError(w, r, store.ErrInvalidAccessRequest)
			return
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		limit, err = strconv.Atoi(v)
		if err != nil {
			writeAccessRequestError(w, r, store.ErrInvalidAccessRequest)
			return
		}
	}
	if r.URL.Query().Get("view") == "all" {
		f := store.AccessRequestSearch{
			Query:  r.URL.Query().Get("q"),
			Status: r.URL.Query().Get("status"),
			Offset: offset,
			Limit:  limit,
		}
		parse := func(name string) (*time.Time, bool) {
			value := r.URL.Query().Get(name)
			if value == "" {
				return nil, true
			}
			parsed, parseErr := time.Parse(time.RFC3339, value)
			if parseErr != nil {
				return nil, false
			}
			return &parsed, true
		}
		var ok bool
		if f.From, ok = parse("from"); !ok {
			writeAccessRequestError(w, r, store.ErrInvalidAccessRequest)
			return
		}
		if f.To, ok = parse("to"); !ok {
			writeAccessRequestError(w, r, store.ErrInvalidAccessRequest)
			return
		}
		result, err := s.accessRequests.History(r.Context(), u.ID, f)
		if err != nil {
			writeAccessRequestError(w, r, err)
			return
		}
		writeOK(w, r, 200, result)
		return
	}
	result, err := s.accessRequests.Queue(r.Context(), u.ID, offset, limit)
	if err != nil {
		writeAccessRequestError(w, r, err)
		return
	}
	writeOK(w, r, 200, result)
}

func writeAccessRequestError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidAccessRequest):
		writeError(w, r, 400, codeInvalidArgument, "申请无效：请选择普通能力、具体 Namespace、限时 1–30 天或长期使用，并填写用途")
	case errors.Is(err, store.ErrAccessRequestForbidden):
		writeError(w, r, 403, codeForbidden, "当前账号不能提交或修改申请，平台管理员请直接管理授权")
	case errors.Is(err, store.ErrDelegationDenied):
		writeError(w, r, 403, codeForbidden, "当前委派不能为该对象或范围签发，请刷新或由平台管理员处理")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, r, 404, codeNotFound, "申请不存在或不可见")
	case errors.Is(err, store.ErrConcurrentUpdate), errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, r, 409, codeConflict, "申请、目录或提交内容已变更，请刷新后确认")
	case errors.Is(err, store.ErrAccessRequestLimit):
		writeError(w, r, 409, codeConflict, "申请提交过于频繁或待处理申请已达上限，请稍后重试或先处理已有申请")
	default:
		writeError(w, r, 500, codeInternal, "权限申请操作失败")
	}
}
