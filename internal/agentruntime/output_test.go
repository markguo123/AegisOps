package agentruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type observedCheckpointer struct {
	skillTestCheckpointer
	updates chan []byte
}

func (c *observedCheckpointer) WriteChatCheckpoint(ctx context.Context, run, command string, generation, cursor int64, state json.RawMessage, text store.RuntimeChatText) (int64, error) {
	raw, _ := json.Marshal(text)
	if text.Message != nil {
		raw, _ = json.Marshal(text.Message)
	}
	c.updates <- raw
	return c.skillTestCheckpointer.WriteChatCheckpoint(ctx, run, command, generation, cursor, state, text)
}

func TestRuntimePublishesAnalysisBeforeToolReturns(t *testing.T) {
	cp := &observedCheckpointer{updates: make(chan []byte, 256)}
	entered, release := make(chan struct{}), make(chan struct{})
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/executions") {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(403)
		fmt.Fprint(w, `{"error":{"code":"POLICY_DENIED"}}`)
	}))
	defer api.Close()
	var models atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if models.Add(1) == 1 {
			for i := 0; i < 80; i++ {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"reasoning_content":"visible analysis. "}}]}`)
			}
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"Checking resources."}}]}`)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call1","type":"function","function":{"name":"scan_cluster","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
		} else {
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"Final answer."},"finish_reason":"stop"}]}`)
		}
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer model.Close()
	c, _ := controlclient.New(api.URL, api.Client())
	e := &GeneralEngine{API: c, Checkpoints: cp, Config: &config.Config{LLM: config.LLMConfig{Stream: true, ModelProfiles: []config.ModelProfile{{ID: "model", Model: "model", Endpoint: model.URL}}}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.Resume(ctx, controlclient.RunClaim{RunID: "run", OwnerID: "session", OwnerType: "session", ClaimGeneration: 1, ModelID: "model", Skills: []byte("[]"), Input: []byte(`{"mode":"cluster","query":"test"}`)}, controlclient.RunCheckpoint{State: []byte("{}")})
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		close(release)
		t.Fatal("tool never entered")
	}
	visible := false
	for len(cp.updates) > 0 {
		visible = strings.Contains(string(<-cp.updates), "visible analysis.") || visible
	}
	close(release)
	if !visible {
		t.Error("analysis not checkpointed before tool completion")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeMessageOutputVariants(t *testing.T) {
	for _, tc := range []struct{ name, reasoning, body string }{
		{"text-only", "", "正文答案。"},
		{"reasoning-and-text", "公开分析。", "正文答案。"},
		{"reasoning-only", "公开分析。", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				delta, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"reasoning_content": tc.reasoning, "content": tc.body}, "finish_reason": "stop"}}})
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", delta)
			}))
			defer model.Close()
			cp := &skillTestCheckpointer{}
			e := &GeneralEngine{Checkpoints: cp, Config: &config.Config{LLM: config.LLMConfig{Stream: true, ModelProfiles: []config.ModelProfile{{ID: "model", Model: "model", Endpoint: model.URL}}}}}
			result, err := e.Resume(t.Context(), controlclient.RunClaim{RunID: "run", OwnerType: "session", OwnerID: "session", ClaimGeneration: 1, ModelID: "model", Skills: []byte("[]"), Input: []byte(`{"mode":"general","query":"hello"}`)}, controlclient.RunCheckpoint{State: []byte("{}")})
			if err != nil || result.Status != "succeeded" {
				t.Fatalf("result: %+v %v", result, err)
			}
			finals, reasoning := 0, false
			for _, v := range cp.progress {
				if v.Message == nil {
					continue
				}
				if v.Message.Purpose == sse.PurposeFinal {
					finals++
					if strings.TrimSpace(v.Text) == "" {
						t.Fatal("missing visible conclusion")
					}
				}
				for _, p := range v.Message.Parts {
					reasoning = reasoning || p.Type == sse.PartReasoning && p.Text != ""
				}
			}
			if finals != 1 || reasoning != (tc.reasoning != "") {
				t.Fatalf("finals=%d reasoning=%v", finals, reasoning)
			}
		})
	}
}

func TestRuntimeReasoningDeltasDoNotBlockToolDispatch(t *testing.T) {
	for _, n := range []int{1, 80} {
		var hits, models atomic.Int32
		api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/executions") {
				hits.Add(1)
			}
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":{"code":"POLICY_DENIED"}}`)
		}))
		defer api.Close()
		m := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if models.Add(1) == 1 {
				for i := 0; i < n; i++ {
					fmt.Fprintln(w, `data: {"choices":[{"delta":{"reasoning_content":"x"}}]}`)
				}
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call1","type":"function","function":{"name":"scan_cluster","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
			} else {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
			}
			fmt.Fprintln(w, "data: [DONE]")
		}))
		defer m.Close()
		c, _ := controlclient.New(api.URL, api.Client())
		e := &GeneralEngine{API: c, Checkpoints: &skillTestCheckpointer{}, Config: &config.Config{LLM: config.LLMConfig{Stream: true, ModelProfiles: []config.ModelProfile{{ID: "test-model", Model: "test-model", Endpoint: m.URL}}}}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		done := make(chan string, 1)
		go func() {
			v, err := e.Resume(ctx, controlclient.RunClaim{RunID: "run", OwnerID: "session", OwnerType: "session", ClaimGeneration: 1, ModelID: "test-model", Skills: []byte("[]"), Input: []byte(`{"mode":"cluster","query":"test"}`)}, controlclient.RunCheckpoint{State: []byte("{}")})
			done <- fmt.Sprint(v.Status, err)
		}()
		select {
		case s := <-done:
			t.Log(n, s, hits.Load(), models.Load())
			if hits.Load() != 1 || models.Load() != 2 || s != "succeeded<nil>" {
				t.Errorf("unexpected outcome for %d deltas", n)
			}
		case <-time.After(1500 * time.Millisecond):
			t.Errorf("Resume blocked after cancellation for %d deltas", n)
			b := make([]byte, 1<<20)
			l := runtime.Stack(b, true)
			for _, s := range strings.Split(string(b[:l]), "\n\n") {
				if strings.Contains(s, "GeneralEngine") {
					t.Log(n, hits.Load(), models.Load(), s[:min(1000, len(s))])
				}
			}
		}
		cancel()
	}
}
