package agentruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type liveCheckpointer struct {
	skillTestCheckpointer
	mu     sync.Mutex
	events []sse.Event
	deltas []sse.MessageDeltaData
	first  chan struct{}
	once   sync.Once
}

func (c *liveCheckpointer) WriteChatCheckpoint(ctx context.Context, run, key string, generation, cursor int64, state json.RawMessage, text store.RuntimeChatText) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	next, err := c.skillTestCheckpointer.WriteChatCheckpoint(ctx, run, key, generation, cursor, state, text)
	if text.Message != nil {
		for _, part := range text.Message.Parts {
			if part.Text != "" && text.Message.Status == sse.MessageStreaming {
				c.once.Do(func() { close(c.first) })
			}
		}
	}
	return next, err
}
func (c *liveCheckpointer) PublishDelta(_ context.Context, _ string, _ int64, _ uint64, delta sse.MessageDeltaData) error {
	c.mu.Lock()
	c.deltas = append(c.deltas, delta)
	c.mu.Unlock()
	c.once.Do(func() { close(c.first) })
	return nil
}
func TestGeneralRuntimeStreamsBeforeModelCompletes(t *testing.T) {
	output := &liveCheckpointer{first: make(chan struct{})}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": strings.Repeat("visible progress ", 30)}}}})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		w.(http.Flusher).Flush()
		select {
		case <-output.first:
		case <-time.After(2 * time.Second):
			t.Error("no live text checkpoint before model completion")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	engine := &GeneralEngine{Checkpoints: output, Config: &config.Config{LLM: config.LLMConfig{Stream: true, ModelProfiles: []config.ModelProfile{{ID: "profile_test", Model: "test", Endpoint: model.URL, ContextWindow: 65536, MaxTokens: 4096}}}}}
	run := controlclient.RunClaim{RunID: "stream-run", OwnerType: "session", OwnerID: "session", ModelID: "profile_test", ClaimGeneration: 1, Skills: json.RawMessage(`[]`), Input: json.RawMessage(`{"mode":"general","query":"hello"}`)}
	result, err := engine.Resume(t.Context(), run, controlclient.RunCheckpoint{State: json.RawMessage(`{}`)})
	if err != nil || result.Status != "succeeded" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	select {
	case <-output.first:
	default:
		t.Fatal("no durable text checkpoint before model completion")
	}
}
