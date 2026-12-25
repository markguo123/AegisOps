package store

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"testing"
	"time"
)

func TestPersonalRunApproval(t *testing.T) { runPersonalRunApproval(t, newTestStore(t).(*dbStore)) }
func TestPersonalRunApprovalMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runPersonalRunApproval(t, db.(*dbStore))
}
func runPersonalRunApproval(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Sessions().Create(ctx, &session.Session{ID: "session", UserID: "owner"}))
	must(db.CreateRun(ctx, RunSpec{RunID: "run", SessionID: "session", Status: "pending", Input: "{}", Skills: "[]"}))
	requireV19Error(t, db.CreateRun(ctx, RunSpec{RunID: "second", SessionID: "session", Status: "pending", Input: "{}", Skills: "[]"}), ErrActiveRunConflict)
	must(db.CreateCanonicalExecution(ctx, ExecutionSpec{ExecutionID: "execution", SessionID: "session", RunID: "run", ToolCallID: "call", ApprovalID: "approval", ActorID: "owner", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", CredentialVersion: "version", SpecDigest: "digest"}, "pending_approval"))
	spec := ApprovalSpec{ApprovalID: "approval", SessionID: "session", RunID: "run", ActorID: "owner", Proposer: "runtime", SpecDigest: "digest", ExecutionIDs: []string{"execution"}}
	wrong := spec
	wrong.ActorID = "other"
	if err := db.CreateApproval(ctx, wrong); err == nil {
		t.Fatal("cross-owner personal approval accepted")
	}
	must(db.CreateApproval(ctx, spec))
	approval, err := db.GetApproval(ctx, "approval")
	must(err)
	if approval.TaskID != "" || approval.SessionID != "session" || approval.OriginType != "session" {
		t.Fatal("personal approval source lost")
	}
	run, err := db.ClaimRun(ctx, "runtime", time.Minute)
	must(err)
	if run == nil || run.TaskID != "" || run.SessionID != "session" {
		t.Fatal("personal run not claimable")
	}
	view, err := db.ReadRunExecution(ctx, run.Fence, "execution")
	must(err)
	if view.Status != "pending_approval" || view.SpecDigest != "digest" {
		t.Fatal("runtime did not read its execution")
	}
	otherFence := run.Fence
	otherFence.WorkerID = "other"
	_, err = db.ReadRunExecution(ctx, otherFence, "execution")
	requireV19Error(t, err, ErrRunClaimConflict)
	must(db.CreateCanonicalExecution(ctx, ExecutionSpec{ExecutionID: "foreign", SessionID: "foreign-session", RunID: "run", ToolCallID: "foreign-call", ApprovalID: "foreign-approval", ActorID: "owner", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", SpecDigest: "digest"}, "pending_approval"))
	_, err = db.ReadRunExecution(ctx, run.Fence, "foreign")
	requireV19Error(t, err, ErrNotFound)
	key := ExecutionRequestKey{Principal: "runtime", Method: "PUT", Path: "/runs/run/checkpoint", Key: "wait", Fingerprint: "wait"}
	receipt, err := db.WriteRunWaitingCheckpointRequest(ctx, key, run.Fence, 0, `{"approvalId":"approval"}`)
	must(err)
	if receipt.Status != "waiting" {
		t.Fatal("pending approval did not suspend run")
	}
	requireV19Error(t, db.DecideApproval(ctx, "approval", 1, "approve", "other"), ErrApprovalConflict)
	must(db.DecideApproval(ctx, "approval", 1, "approve", "owner"))
	state, err := db.GetExecutionStartState(ctx, "execution")
	must(err)
	if state.Status != "approved" || state.TaskID.Valid || state.SessionID.String != "session" {
		t.Fatal("personal execution binding changed")
	}
	recovered, err := db.ClaimRun(ctx, "runtime2", time.Minute)
	must(err)
	if recovered == nil || recovered.RunID != "run" || recovered.Fence.Generation != run.Fence.Generation+1 {
		t.Fatal("approval did not wake original run")
	}
	requireV19Error(t, db.FinishRun(ctx, run.Fence, "succeeded", "stale", ""), ErrRunClaimConflict)
	must(db.FinishRun(ctx, recovered.Fence, "succeeded", "observed", ""))
	must(db.CreateRun(ctx, RunSpec{RunID: "next", SessionID: "session", Status: "pending", Input: "{}", Skills: "[]"}))
	var tasks int
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&tasks))
	if tasks != 0 {
		t.Fatal("personal source created virtual task")
	}
}
