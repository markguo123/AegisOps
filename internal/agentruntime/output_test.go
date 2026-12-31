package agentruntime

import (
	"context"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
