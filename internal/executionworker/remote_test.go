package executionworker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
)

type remoteTestDispatcher func(context.Context, DispatchRequest) (Outcome, error)

func (d remoteTestDispatcher) Dispatch(ctx context.Context, req DispatchRequest) (Outcome, error) {
	return d(ctx, req)
}

func TestRemoteWorkerUsesFencedAPI(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		name := "dispatch"
		if recovery {
			name = "reconcile"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			const executionPath = "/internal/v1/executions/execution"
			var requests []string
			var dispatchID, consumeKey string
			consumes := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					ClaimGeneration int64
					DispatchID      string
					ResultID        string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				requests = append(requests, r.URL.Path)
				switch r.URL.Path {
				case "/internal/v1/executions/claims":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
						"claimGeneration": 2, "leaseUntil": time.Now().Add(30 * time.Second), "revision": 3, "recovery": recovery, "dispatchId": "original",
						"executionSpec": map[string]any{"executionId": "execution", "executorType": "cluster_tool", "toolName": "kubectl", "toolVersion": "1", "specDigest": "digest"},
					}})
					return
				case executionPath + "/start-permits":
					_, _ = w.Write([]byte(`{"data":{"permitId":"permit","targetLeaseRef":"lease","expiresAt":"2035-01-01T00:00:00Z"}}`))
				case "/internal/v1/start-permits/permit/consume":
					consumes++
					if consumes == 1 {
						dispatchID, consumeKey = body.DispatchID, r.Header.Get("Idempotency-Key")
						w.WriteHeader(503)
						_, _ = w.Write([]byte(`{"error":{"code":"DEPENDENCY_UNAVAILABLE","retryable":true}}`))
						return
					}
					if body.DispatchID != dispatchID || r.Header.Get("Idempotency-Key") != consumeKey {
						t.Error("consume replay changed identity")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"permitId": "permit", "dispatchId": dispatchID, "consumedAt": time.Now()}})
				case executionPath + "/started":
					if body.DispatchID != dispatchID {
						t.Error("start receipt lost dispatch binding")
					}
					_, _ = w.Write([]byte(`{"data":{"status":"running","revision":4}}`))
				case executionPath + "/results":
					if body.ResultID != "dispatch-"+dispatchID {
						t.Error("result lost dispatch binding")
					}
					_, _ = w.Write([]byte(`{"data":{"status":"succeeded","revision":5}}`))
				case executionPath + "/reconciliation":
					if body.DispatchID != "original" {
						t.Error("recovery changed the original dispatch")
					}
					_, _ = w.Write([]byte(`{"data":{"status":"needs_review","revision":4}}`))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
				if body.ClaimGeneration != 2 {
					t.Errorf("incorrect generation: %d", body.ClaimGeneration)
				}
			}))
			defer server.Close()
			api, err := controlclient.New(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			dispatched := 0
			worker, err := NewRemote(api, []controlclient.Capability{{ToolName: "kubectl", ToolVersion: "1"}},
				remoteTestDispatcher(func(_ context.Context, req DispatchRequest) (Outcome, error) {
					dispatched++
					if req.Permit.DispatchID != dispatchID || !req.Permit.ConsumedAt.Valid || req.Permit.TargetLeaseRef != "lease" || req.Claim.Fence.Generation != 2 {
						t.Errorf("dispatcher received invalid authorization: %+v", req)
					}
					return Outcome{Confirmed: true, Goal: GoalMet}, nil
				}), Config{ExecutorType: "cluster_tool", WorkerID: "worker"})
			if err != nil {
				t.Fatal(err)
			}
			claim, err := worker.claim(ctx, "cluster_tool", "worker", 30*time.Second)
			if err != nil || claim == nil {
				t.Fatalf("claim %+v: %v", claim, err)
			}
			if err := worker.execute(ctx, *claim); err != nil {
				t.Fatal(err)
			}
			want := []string{"/internal/v1/executions/claims", executionPath + "/start-permits",
				"/internal/v1/start-permits/permit/consume", "/internal/v1/start-permits/permit/consume",
				executionPath + "/started", executionPath + "/results"}
			wantDispatches := 1
			if recovery {
				want = []string{"/internal/v1/executions/claims", executionPath + "/reconciliation"}
				wantDispatches = 0
			}
			if !slices.Equal(requests, want) || dispatched != wantDispatches {
				t.Fatalf("requests=%v dispatches=%d", requests, dispatched)
			}
		})
	}
}
