package agentruntime

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func TestRuntimeFlowPreservesAgentCancellation(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(time.Minute))
	cancel()
	called := false
	flow := runtimeTextFlow(func(received context.Context, _ sse.Event) {
		called = true
		if received.Err() != context.Canceled {
			t.Fatalf("Agent cancellation lost: %v", received.Err())
		}
		if _, ok := received.Deadline(); !ok {
			t.Fatal("Agent deadline lost")
		}
	})
	flow.Emit(ctx, sse.Event{})
	if !called {
		t.Fatal("event not delivered")
	}
}

type blockingProgressCheckpoint struct {
	completed bool
}

func (c *blockingProgressCheckpoint) WriteChatCheckpoint(ctx context.Context, _, _ string, _, cursor int64, _ json.RawMessage, text store.RuntimeChatText) (int64, error) {
	if text.Complete {
		c.completed = text.Text != ""
		return cursor + 1, nil
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

func TestProgressWriteHonorsAgentTimeoutAndClosesTurn(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unexpected dispatch during progress failure")
		}
		_, _ = w.Write([]byte(`{"data":{"cursor":0,"revision":1,"checkpoint":{}}}`))
	}))
	defer api.Close()
	client, err := controlclient.New(api.URL, api.Client())
	if err != nil {
		t.Fatal(err)
	}
	checkpoints := &blockingProgressCheckpoint{}
	engine := &GeneralEngine{API: client, Checkpoints: checkpoints, Config: &config.Config{
		LLM:   config.LLMConfig{ModelProfiles: []config.ModelProfile{{ID: "test-model", Model: "test-model", Endpoint: api.URL}}},
		Agent: config.AgentConfig{Timeout: 50 * time.Millisecond},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := engine.Resume(ctx, controlclient.RunClaim{RunID: "run", ClaimGeneration: 1, OwnerType: "session", OwnerID: "session", ModelID: "test-model", Skills: json.RawMessage("[]"), Input: json.RawMessage(`{"mode":"general","query":"hello"}`)}, controlclient.RunCheckpoint{State: json.RawMessage("{}")})
	if err != nil || result.Status != "failed" || !checkpoints.completed || ctx.Err() != nil {
		t.Fatalf("timeout failed to close turn: %+v %v completed=%v context=%v", result, err, checkpoints.completed, ctx.Err())
	}
}
