package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func (h *Handler) readRunSkill(w http.ResponseWriter, r *http.Request, identity Identity, runID string) {
	var req struct {
		Generation int64  `json:"claimGeneration"`
		Tool       string `json:"tool"`
		Name       string `json:"name,omitempty"`
	}
	if r.URL.RawQuery != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "Skill 请求无效")
		return
	}
	if !decode(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Generation <= 0 || !((req.Tool == "list_skills" || req.Tool == "preload_skills") && req.Name == "" ||
		req.Tool == "fetch_skill" && req.Name != "" && len(req.Name) <= 256) {
		fail(w, r, 400, "INVALID_ARGUMENT", "Skill 请求无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	fence := store.RunFence{RunID: runID, WorkerID: holderID(identity), Generation: req.Generation}
	run, err := h.runtime.Authorize(ctx, fence)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	var input session.RuntimeChatInput
	if run.TaskID != "" || run.SessionID == "" || run.TurnID == "" ||
		json.Unmarshal([]byte(run.Input), &input) != nil || input.Mode != session.ModeCluster ||
		slices.ContainsFunc(input.DisabledTools, func(name string) bool { return strings.TrimSpace(name) == req.Tool }) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	db, ok := h.runtime.Store.(interface {
		Skills() store.SkillStore
		Audit() store.AuditStore
	})
	if !ok {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "Skill 服务尚未就绪")
		return
	}
	reg, err := service.ReadEnabledSkillRegistry(ctx, db.Skills())
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	if req.Tool == "preload_skills" {
		var names []string
		if json.Unmarshal([]byte(run.Skills), &names) != nil || len(names) == 0 {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		selected, _, err := service.SelectChatSkills(reg, "", names)
		if err != nil {
			reply(w, r, 200, tools.ResultErrorWithCode("SKILL_UNAVAILABLE", "显式指定的 Skill 已不可用，请检查启用状态后重试。"), nil)
			return
		}
		var prompt strings.Builder
		prompt.WriteString(service.SkillContextHeader)
		for _, sk := range selected {
			if prompt.Len()+len(sk.Name)+len(sk.Description)+len(sk.Body)+8 > 256<<10 {
				reply(w, r, 200, tools.ResultErrorWithCode("SKILL_TOO_LARGE", "显式指定的 Skill 正文过长，请减少本轮选择。"), nil)
				return
			}
			prompt.WriteString("\n\n### " + sk.Name + "\n" + sk.Description + "\n\n" + sk.Body)
		}
		for _, sk := range selected {
			now := time.Now().UTC()
			if err := db.Audit().Write(ctx, &store.AuditEvent{
				Timestamp: now, SessionID: run.SessionID, TurnID: run.TurnID,
				Action: store.ActionSkillRun, EventType: store.AuditEventSkillRun, Operation: "retrieve",
				ResourceKind: "Skill", ResourceName: sk.Name, Status: "success", ResultSummary: `{"hit":"explicit"}`,
			}); err != nil {
				runtimeFailure(w, r, err)
				return
			}
			if counter, ok := db.Skills().(interface {
				RecordEnabledHit(context.Context, string, time.Time) error
			}); ok {
				if err := counter.RecordEnabledHit(ctx, sk.Name, now); err != nil {
					runtimeFailure(w, r, err)
					return
				}
			}
		}
		reply(w, r, 200, tools.ToolResult{Text: security.NewRedactor().Redact(prompt.String())}, nil)
		return
	}
	for _, tool := range tools.NewSkillsTools(reg) {
		if tool.Name() != req.Tool {
			continue
		}
		args, err := json.Marshal(map[string]string{"name": req.Name})
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		result, err := tool.Execute(ctx, args)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		status := "success"
		payload, _ := result.Data.(map[string]any)
		if result.ErrorCode != "" || payload["error"] != nil {
			status = "failed"
		}
		if err := db.Audit().Write(ctx, &store.AuditEvent{
			Timestamp: time.Now().UTC(), SessionID: run.SessionID, TurnID: run.TurnID,
			Action: store.ActionSkillRun, EventType: store.AuditEventSkillRun,
			Operation: req.Tool, ResourceKind: "Skill", ResourceName: security.NewRedactor().Redact(req.Name),
			Status: status,
		}); err != nil {
			runtimeFailure(w, r, err)
			return
		}
		raw, err := json.Marshal(result)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		reply(w, r, 200, json.RawMessage(store.RedactJSONPayload(string(raw))), nil)
		return
	}
}
