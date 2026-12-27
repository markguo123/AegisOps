package controlclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRuntimeClaimCheckpointAndCompletion(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Request-ID") == "" {
			t.Error("missing request identity")
		}
		switch r.URL.Path {
		case "/internal/v1/runs/claims":
			var input struct {
				WorkerID     string   `json:"workerId"`
				Capabilities []string `json:"capabilities"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.WorkerID != "runtime-1" ||
				len(input.Capabilities) != 1 || input.Capabilities[0] != "agent.v1" ||
				r.Header.Get("Idempotency-Key") != "claim-key" {
				t.Error("incorrect runtime claim body")
			}
			_, _ = w.Write([]byte(`{"data":{"runId":"run","claimGeneration":4,"leaseUntil":"2035-01-01T00:00:00Z","revision":11,"input":{"query":"inspect"},"recoveryReason":"expired"}}`))
		case "/internal/v1/runs/run/checkpoint":
			if r.Method != http.MethodGet || r.URL.Query().Get("claimGeneration") != "4" {
				t.Error("checkpoint read did not retain claim generation")
			}
			_, _ = w.Write([]byte(`{"data":{"checkpoint":{"safe":"text"},"cursor":8,"revision":11}}`))
		case "/internal/v1/runs/run/completion":
			var body struct {
				ClaimGeneration int64
				ExpectedCursor  int64
				Status          string
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ClaimGeneration != 4 ||
				body.ExpectedCursor != 8 || body.Status != "succeeded" || r.Header.Get("Idempotency-Key") != "completion-key" {
				t.Error("completion did not retain checkpoint cursor and claim generation")
			}
			_, _ = w.Write([]byte(`{"data":{"status":"succeeded","cursor":8,"revision":12}}`))
		default:
			t.Errorf("unexpected runtime API path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	c, err := New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	run, err := c.ClaimRun(ctx, "claim-key", "runtime-1", 0)
	if err != nil || run == nil || run.RecoveryReason != "expired" {
		t.Fatalf("unexpected runtime claim: %+v %v", run, err)
	}
	checkpoint, err := c.ReadCheckpoint(ctx, "read-key", run.RunID, run.ClaimGeneration)
	if err != nil || checkpoint.Cursor != 8 {
		t.Fatalf("unexpected checkpoint: %+v %v", checkpoint, err)
	}
	completion, err := c.CompleteRun(ctx, "completion-key", run.RunID, run.ClaimGeneration, checkpoint.Cursor, "succeeded", "done", nil)
	if err != nil || completion.Revision != 12 {
		t.Fatalf("unexpected completion: %+v %v", completion, err)
	}
}
