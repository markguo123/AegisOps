package agentruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
)

func TestRunnerRunsIndependentSessionsWhileFirstIsBlocked(t *testing.T) {
	var claimed atomic.Int32
	first := make(chan struct{})
	second := make(chan struct{})
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/internal/v1/runs/claims":
			n := claimed.Add(1)
			if n > 2 {
				w.WriteHeader(204)
				return
			}
			id := "first"
			if n == 2 {
				id = "second"
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"runId": id, "claimGeneration": 1, "revision": 1, "input": map[string]string{"query": "test"}, "leaseUntil": time.Now().Add(time.Minute)}})
		case r.Method == "GET":
			w.Write([]byte(`{"data":{"cursor":0,"revision":1,"checkpoint":{}}}`))
		default:
			w.Write([]byte(`{"data":{"status":"succeeded","cursor":1,"revision":2}}`))
		}
	}))
	defer api.Close()
	client, _ := controlclient.New(api.URL, api.Client())
	runner, _ := New(client, "runtime", testEngine(func(ctx context.Context, c controlclient.RunClaim, _ controlclient.RunCheckpoint) (Result, error) {
		if c.RunID == "first" {
			close(first)
			<-ctx.Done()
			return Result{}, ctx.Err()
		}
		select {
		case <-first:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		close(second)
		return Result{Cursor: 1, Status: "succeeded"}, nil
	}), RunnerOptions{Concurrency: 2})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(ctx) }()
	defer cancel()
	select {
	case <-second:
	case <-time.After(3 * time.Second):
		t.Fatal("second session blocked by first")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("workers did not stop")
	}
}
func TestExhaustedCheckpointBudgetClosesWithoutModelReplay(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected dispatch")
		}
		w.Write([]byte(`{"data":{"cursor":5,"revision":1,"checkpoint":{"activeMillis":100}}}`))
	}))
	defer api.Close()
	client, _ := controlclient.New(api.URL, api.Client())
	cp := &skillTestCheckpointer{}
	e := &GeneralEngine{API: client, Checkpoints: cp, Config: &config.Config{Agent: config.AgentConfig{Timeout: 50 * time.Millisecond}}}
	result, err := e.Resume(t.Context(), controlclient.RunClaim{RunID: "run", ClaimGeneration: 1}, controlclient.RunCheckpoint{State: []byte(`{"activeMillis":100}`)})
	if err != nil || result.Status != "failed" || !cp.text.Complete || cp.text.Text == "" {
		t.Fatalf("budget failed to close: %+v %v", result, err)
	}
}
