package agentruntime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
)

func TestGeneralRuntimeDoesNotReportPortalAsIterationLimit(t *testing.T) {
	for _, portal := range []bool{true, false} {
		name := "json-completion"
		if portal {
			name = "portal"
		}
		t.Run(name, func(t *testing.T) {
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if portal {
					w.Header().Set("Content-Type", "text/html")
					_, _ = w.Write([]byte("<html>portal-login-fixture</html>"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello"},"finish_reason":"stop"}]}`))
			}))
			defer model.Close()
			checkpoints := &skillTestCheckpointer{}
			engine := &GeneralEngine{Checkpoints: checkpoints, Config: &config.Config{LLM: config.LLMConfig{
				Stream: true, ModelProfiles: []config.ModelProfile{{ID: "profile_test", Model: "test", Endpoint: model.URL, ContextWindow: 65536, MaxTokens: 4096}},
			}}}
			run := controlclient.RunClaim{RunID: "general-run", OwnerType: "session", OwnerID: "session", ModelID: "profile_test", ClaimGeneration: 1, Skills: json.RawMessage(`[]`), Input: json.RawMessage(`{"mode":"general","query":"hello"}`)}
			result, err := engine.Resume(t.Context(), run, controlclient.RunCheckpoint{State: json.RawMessage(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			if portal {
				if result.Status != "failed" || checkpoints.text.Text == "" || strings.Contains(checkpoints.text.Text, "MAX_ITERATIONS") || strings.Contains(checkpoints.text.Text, "portal-login-fixture") {
					t.Fatalf("invalid portal result: %+v, text=%q", result, checkpoints.text.Text)
				}
			} else if result.Status != "succeeded" || checkpoints.text.Text != "hello" {
				t.Fatalf("valid model reply lost: %+v", result)
			}
		})
	}
}
