package agentruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestApprovalCheckpointPreservesActiveBudget(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Checkpoint generalState }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Checkpoint.ActiveMillis < 200 {
			t.Errorf("spent budget lost: %d", body.Checkpoint.ActiveMillis)
		}
		w.Write([]byte(`{"data":{"status":"waiting","cursor":2,"revision":3}}`))
	}))
	defer api.Close()
	c, _ := controlclient.New(api.URL, api.Client())
	e := &GeneralEngine{API: c, budgetUsed: 200 * time.Millisecond, budgetStarted: time.Now()}
	result, state, err := e.suspendPlatformTool(t.Context(), controlclient.RunClaim{RunID: "run", ClaimGeneration: 1}, 1, llm.ToolCall{}, tools.DeferredExecution{ApprovalID: "approval"}, nil, 2)
	if err != nil || !result.Waiting {
		t.Fatalf("suspend: %+v %v", result, err)
	}
	var decoded generalState
	json.Unmarshal(state, &decoded)
	if decoded.ActiveMillis < 200 {
		t.Fatal("approval continuation lost budget")
	}
}
func TestToolCallIdentityIsIsolatedAcrossClaims(t *testing.T) {
	var hits, models atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			hits.Add(1)
		}
		w.WriteHeader(403)
		w.Write([]byte(`{"error":{"code":"POLICY_DENIED"}}`))
	}))
	defer api.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := models.Add(1)
		if n%2 == 1 {
			namespace := "first"
			if n > 1 {
				namespace = "second"
			}
			arguments, _ := json.Marshal(map[string]string{"namespace": namespace})
			response := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "same-id", "type": "function", "function": map[string]any{"name": "scan_cluster", "arguments": string(arguments)}}}}, "finish_reason": "tool_calls"}}}
			json.NewEncoder(w).Encode(response)
		} else {
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
		}
	}))
	defer model.Close()
	client, _ := controlclient.New(api.URL, api.Client())
	e := &GeneralEngine{API: client, Config: &config.Config{LLM: config.LLMConfig{ModelProfiles: []config.ModelProfile{{ID: "model", Model: "test", Endpoint: model.URL}}}}}
	for _, id := range []string{"first", "second"} {
		e.Checkpoints = &skillTestCheckpointer{}
		result, err := e.Resume(context.Background(), controlclient.RunClaim{RunID: id, OwnerID: id, OwnerType: "session", ClaimGeneration: 1, ModelID: "model", Skills: []byte("[]"), Input: []byte(`{"mode":"cluster","query":"test"}`)}, controlclient.RunCheckpoint{State: []byte("{}")})
		if err != nil || result.Status != "succeeded" {
			t.Fatalf("resume: %+v %v", result, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("second claim falsely reused first identity, proposals=%d", hits.Load())
	}
}
