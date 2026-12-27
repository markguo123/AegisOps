package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
)

func TestFrozenChatExecutionMySQL(t *testing.T) {
	db := openMySQLIsolated(t).(*dbStore)
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, status, disposition string
		start                     bool
		finish                    bool
	}{
		{"never-dispatched", "failed", "not_dispatched", false, false},
		{"determinate", "succeeded", "confirmed_return", true, true},
		{"unknown", "needs_review", "effects_unknown", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.name
			in := &sse.Interaction{InteractionID: "approve-" + id, TurnID: id, ToolCallID: id, Kind: sse.InteractionApproval, Status: sse.InteractionApproved}
			tool := &sse.ToolCall{ToolCallID: id, TurnID: id, Name: "kubectl", Status: sse.ToolRunning}
			spec := ExecutionSpec{ExecutionID: id, SessionID: id, ToolCallID: id, ApprovalID: in.InteractionID,
				ActorID: "owner", ExecutorType: "cluster_tool", ToolName: "kubectl", ToolVersion: "1",
				Arguments: `{"command":"kubectl exec -n team api -c app -- id"}`, Target: `{"clusterId":"cluster"}`,
				IdentityRef: "{}", ContentRefs: "[]", OutputPolicy: "{}", CredentialVersion: "version", SpecDigest: "digest"}
			if tc.finish {
				spec.ToolName = "scale_deployment"
				spec.Arguments = `{"Replicas":3}`
				spec.Target = `{"clusterId":"cluster","namespace":"team","name":"api","uid":"deployment-uid","resourceVersion":"301","kind":"Deployment","group":"apps","resource":"deployments"}`
			}
			first, err := db.CommitChat(ctx, ChatCommit{
				SessionID: id, CommandID: "approve",
				Turn:         &session.Turn{ID: id, SessionID: id, Status: session.TurnRunning},
				Interactions: []*sse.Interaction{in}, Tools: []*sse.ToolCall{tool},
				Executions: []*ApprovedExecution{{
					ID: id, ApprovalID: in.InteractionID, ToolCallID: id, UserID: "owner", ClusterID: "cluster",
					ToolName: "kubectl", Arguments: []byte(spec.Arguments), Inline: true, WorkerSpec: &spec,
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if claim, err := db.ClaimCanonicalExecution(ctx, "cluster_tool", "worker", time.Minute); err != nil || claim != nil {
				t.Fatalf("inline approval offered for Worker dispatch: %+v %v", claim, err)
			}
			if tc.start {
				if err := db.BeginChatInlineDispatch(ctx, id, id); err != nil {
					t.Fatal(err)
				}
				if err := db.BeginChatInlineDispatch(ctx, id, id); !errors.Is(err, ErrExecutionClaimConflict) {
					t.Fatalf("second dispatch did not fail closed: %v", err)
				}
			}
			if tc.finish {
				tool.Status = sse.ToolSucceeded
				_, err := db.CommitChat(ctx, ChatCommit{SessionID: id, CommandID: "result", ExpectedHead: first.Head, Tools: []*sse.ToolCall{tool}})
				if err != nil {
					t.Fatal(err)
				}
			} else if err := db.InterruptChatRun(ctx, id); err != nil {
				t.Fatal(err)
			}
			var status, disposition string
			if err := db.db.QueryRowContext(ctx, `SELECT status, JSON_UNQUOTE(JSON_EXTRACT(result_summary,'$.submissionStatus'))
				FROM executions WHERE execution_id = ?`, id).Scan(&status, &disposition); err != nil {
				t.Fatal(err)
			}
			if status != tc.status || disposition != tc.disposition {
				t.Fatalf("status=%s disposition=%s", status, disposition)
			}
			if tc.name == "unknown" {
				claim, err := db.ClaimExecutionRecovery(ctx, "cluster_tool", "reconciler", time.Minute)
				if err != nil || claim == nil || claim.ExecutionID != id || claim.DispatchID != "inline-"+id || !claim.Recovery {
					t.Fatalf("recovery did not preserve dispatch attribution: %+v %v", claim, err)
				}
				err = db.SubmitExecutionReconciliation(ctx, claim.Fence, claim.DispatchID,
					[]ExecutionObservation{{ObservedAt: time.Now(), Source: "execution_ledger"}}, nil, CannotDetermine)
				if err != nil {
					t.Fatal(err)
				}
				if again, err := db.ClaimCanonicalExecution(ctx, "cluster_tool", "worker", time.Minute); err != nil || again != nil {
					t.Fatalf("reconciliation caused re-dispatch: %+v %v", again, err)
				}
			}
		})
	}
}
