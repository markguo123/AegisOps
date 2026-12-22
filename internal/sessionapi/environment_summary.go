package sessionapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// The browser supplies a new, manually written summary. No source transcript,
// tool output or attachments are read by this endpoint.
func (s *Server) handleEnvironmentSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	caller, ok := principalFrom(r)
	if !ok || caller.User == nil || s.platform == nil || s.platform.Grants == nil {
		writeSessionAccessError(w, session.ErrForbidden)
		return
	}
	source, err := s.readableSession(r, id)
	if err != nil || source.UserID != caller.User.ID || source.Mode != session.ModeGeneral || !s.covered(r.Context(), source, caller.User.ID) {
		writeSessionAccessError(w, session.ErrNotFound)
		return
	}
	var body struct {
		ClusterID string `json:"clusterId"`
		Summary   string `json:"summary"`
		Confirm   bool   `json:"confirm"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, errors.New("请提供目标集群和纯文本需求摘要"))
		return
	}
	summary := strings.TrimSpace(body.Summary)
	if body.ClusterID == "" || summary == "" || utf8.RuneCountInString(summary) > 500 || strings.Contains(summary, "```") ||
		strings.ContainsAny(summary, "\r\n") || strings.IndexFunc(summary, unicode.IsControl) >= 0 {
		writeError(w, http.StatusBadRequest, errors.New("请输入一行不超过 500 字的需求摘要"))
		return
	}
	action := "session.environment_summary.preview"
	if body.Confirm {
		action = "session.environment_summary.confirm"
	}
	access, err := s.platform.Grants.EffectiveAccess(r.Context(), caller.User.ID, body.ClusterID)
	if err != nil || len(access.Coverage().Targets) == 0 {
		if s.audit != nil {
			_ = s.audit(r.Context(), store.AuditEvent{Action: action, EventType: store.AuditEventSession, SessionID: id, UserID: caller.User.ID, Status: "denied"})
		}
		writeError(w, http.StatusForbidden, errors.New("目标环境当前不可用或无对话权限"))
		return
	}
	summary = security.NewRedactor().Redact(summary)
	if s.audit == nil || s.audit(r.Context(), store.AuditEvent{
		Action: action, EventType: store.AuditEventSession, SessionID: id, UserID: caller.User.ID,
		ClusterID: body.ClusterID, Status: "success", Payload: `{"sourceMode":"general","targetMode":"cluster"}`,
	}) != nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("暂时无法记录环境切换审计"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"summary": summary}})
}
