package agentruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type skillTestCheckpointer struct {
	states   []json.RawMessage
	progress []store.RuntimeChatText
	text     store.RuntimeChatText
}

func (c *skillTestCheckpointer) WriteChatCheckpoint(_ context.Context, _, _ string, _, cursor int64, state json.RawMessage, text store.RuntimeChatText) (int64, error) {
	c.states = append(c.states, append(json.RawMessage(nil), state...))
	c.progress = append(c.progress, text)
	c.text = text
	return cursor + 1, nil
}

func TestExplicitSkillReachesRuntimeModel(t *testing.T) {
	for _, available := range []bool{true, false} {
		name := "available"
		if !available {
			name = "disabled"
		}
		t.Run(name, func(t *testing.T) {
			const marker = "explicit-skill-content-marker"
			control := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Tool       string `json:"tool"`
					Generation int64  `json:"claimGeneration"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
					r.URL.Path != "/internal/v1/runs/skill-run/skills" || req.Tool != "preload_skills" || req.Generation != 7 {
					t.Errorf("incorrect Skill preload request: %s %+v %v", r.URL.Path, req, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				result := map[string]string{"Text": marker}
				if !available {
					result = map[string]string{"Text": "selected Skill disabled", "ErrorCode": "SKILL_UNAVAILABLE"}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer control.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !available {
					t.Error("unavailable explicit Skill must stop before calling the model")
				}
				var req llm.ChatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("model request: %v", err)
				}
				found := false
				for _, message := range req.Messages {
					found = found || strings.Contains(message.Content, marker)
				}
				if !found {
					t.Error("explicit Skill content missing from model context")
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"runtime reply"},"finish_reason":"stop"}]}`))
			}))
			defer model.Close()
			client, err := controlclient.New(control.URL, control.Client())
			if err != nil {
				t.Fatal(err)
			}
			checkpoints := &skillTestCheckpointer{}
			engine := &GeneralEngine{API: client, Checkpoints: checkpoints, Config: &config.Config{
				LLM: config.LLMConfig{ModelProfiles: []config.ModelProfile{{ID: "test-model", Model: "test-model", Endpoint: model.URL}}},
			}}
			run := controlclient.RunClaim{RunID: "skill-run", ClaimGeneration: 7, OwnerType: "session", OwnerID: "session",
				ModelID: "test-model", Input: json.RawMessage(`{"mode":"cluster","query":"diagnose","disabledTools":["get_deployment","list_skills","fetch_skill"]}`),
				Skills: json.RawMessage(`["picked-skill"]`)}
			result, err := engine.Resume(t.Context(), run, controlclient.RunCheckpoint{State: json.RawMessage(`{}`)})
			for i, raw := range checkpoints.states {
				if checkpoints.progress[i].Complete {
					continue
				}
				var state generalState
				if err := json.Unmarshal(raw, &state); err != nil {
					t.Fatal(err)
				}
				if !state.DisplayProgress || state.Pending != nil || len(state.Messages) != 0 {
					t.Fatalf("progress must not carry an approval continuation: %s", raw)
				}
			}
			wantStatus, wantText := "succeeded", "runtime reply"
			if !available {
				wantStatus, wantText = "failed", "selected Skill disabled"
			}
			if available && (len(checkpoints.progress) < 3 || checkpoints.progress[0].Activity == "" || !checkpoints.progress[len(checkpoints.progress)-2].Complete || checkpoints.progress[len(checkpoints.progress)-2].Text != "runtime reply" || !checkpoints.text.NoMessage) {
				t.Fatal("missing activity, completed model message or final state checkpoint")
			}
			if err != nil || result.Status != wantStatus || result.Cursor != int64(len(checkpoints.progress)) || checkpoints.text.Text != wantText || !checkpoints.text.Complete {
				t.Fatalf("result = %+v, text = %+v, err = %v", result, checkpoints.text, err)
			}
		})
	}
}
