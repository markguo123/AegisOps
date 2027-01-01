package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlapi"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
)

type testEngine func(context.Context, controlclient.RunClaim, controlclient.RunCheckpoint) (Result, error)

func (e testEngine) Resume(ctx context.Context, c controlclient.RunClaim, p controlclient.RunCheckpoint) (Result, error) {
	return e(ctx, c, p)
}

func TestRuntimeRecoversCheckpointBeforeCompleting(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		name := "complete"
		if waiting {
			name = "waiting"
		}
		t.Run(name, func(t *testing.T) {
			var paths []string
			var completionKey string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/internal/v1/runs/claims":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
						"runId": "run", "claimGeneration": 9, "leaseUntil": time.Now().Add(time.Minute),
						"revision": 14, "input": map[string]string{"query": "inspect"}, "recoveryReason": "expired",
					}})
				case "/internal/v1/runs/run/checkpoint":
					if r.URL.Query().Get("claimGeneration") != "9" {
						t.Error("checkpoint read lost recovery generation")
					}
					_, _ = w.Write([]byte(`{"data":{"cursor":11,"revision":14,"checkpoint":{"safe":"prior"}}}`))
				case "/internal/v1/runs/run/completion":
					var body struct {
						ClaimGeneration int64
						ExpectedCursor  int64
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ExpectedCursor != 12 || body.ClaimGeneration != 9 {
						t.Error("completion lost current checkpoint or claim generation")
					}
					key := r.Header.Get("Idempotency-Key")
					if completionKey == "" {
						completionKey = key
						w.WriteHeader(503)
						_, _ = w.Write([]byte(`{"error":{"code":"DEPENDENCY_UNAVAILABLE","retryable":true}}`))
						return
					}
					if key != completionKey {
						t.Error("retry changed completion key")
					}
					_, _ = w.Write([]byte(`{"data":{"status":"succeeded","cursor":12,"revision":15}}`))
				default:
					t.Errorf("unexpected API path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := controlclient.New(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			runner, err := New(client, "runtime", testEngine(func(_ context.Context, claim controlclient.RunClaim, checkpoint controlclient.RunCheckpoint) (Result, error) {
				if claim.RecoveryReason != "expired" || claim.ClaimGeneration != 9 || checkpoint.Cursor != 11 || string(checkpoint.State) != `{"safe":"prior"}` {
					t.Errorf("engine did not receive recovered state: %+v %+v", claim, checkpoint)
				}
				return Result{Waiting: waiting, Cursor: 12, Status: "succeeded"}, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			if worked, err := runner.Poll(context.Background()); err != nil || !worked {
				t.Fatalf("poll: worked=%v err=%v", worked, err)
			}
			want := []string{"/internal/v1/runs/claims", "/internal/v1/runs/run/checkpoint"}
			if !waiting {
				want = append(want, "/internal/v1/runs/run/completion", "/internal/v1/runs/run/completion")
			}
			if !slices.Equal(paths, want) {
				t.Fatalf("runtime calls %v, want %v", paths, want)
			}
		})
	}
}

func TestChatFailureUsesLatestCursor(t *testing.T) {
	var completed bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = w.Write([]byte(`{"data":{"cursor":7,"revision":1,"checkpoint":{}}}`))
			return
		}
		var body struct {
			ExpectedCursor int64
			ChatText       struct {
				Text     string
				Complete bool
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		completed = body.ExpectedCursor == 7 && body.ChatText.Complete && body.ChatText.Text != ""
		_, _ = w.Write([]byte(`{"data":{"cursor":8}}`))
	}))
	defer server.Close()
	client, err := controlclient.New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	engine := &GeneralEngine{API: client, Checkpoints: controlapi.RuntimeClient{Origin: server.URL, HTTP: server.Client()}}
	result, err := engine.failChat(context.Background(), controlclient.RunClaim{RunID: "run", ClaimGeneration: 2}, errors.New("private diagnostic"))
	if err != nil {
		t.Fatal(err)
	}
	engine.Config = &config.Config{}
	result, err = engine.Resume(context.Background(), controlclient.RunClaim{RunID: "run", ClaimGeneration: 2, OwnerType: "session", OwnerID: "session", Skills: json.RawMessage("[]"), Input: json.RawMessage(`{"mode":"general","query":"read"}`)}, controlclient.RunCheckpoint{Cursor: 7, State: json.RawMessage(`{"displayProgress":true,"pending":{"purpose":"secret"},"messages":[{"role":"user","content":"stale"}]}`)})

	if err != nil || !completed || result.Cursor != 8 || result.Status != "failed" {
		t.Fatalf("failure not closed: %+v %v", result, err)
	}
}

// A checkpoint can commit even when its HTTP response is lost. Failure cleanup
// must preserve the authoritative final result instead of replacing it.
func TestChatFailurePreservesCommittedFinalCheckpoint(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("attempted to overwrite committed final checkpoint")
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"cursor":9,"revision":1,"checkpoint":{"finalStatus":"succeeded","summary":"complete"}}}`))
	}))
	defer server.Close()
	client, err := controlclient.New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	engine := &GeneralEngine{API: client, Checkpoints: controlapi.RuntimeClient{Origin: server.URL, HTTP: server.Client()}}
	result, err := engine.failChat(t.Context(), controlclient.RunClaim{RunID: "run", ClaimGeneration: 2}, errors.New("response lost"))
	if err != nil || result.Status != "succeeded" || result.Cursor != 9 {
		t.Fatalf("committed result lost: %+v %v", result, err)
	}
}
