package store

import (
	"context"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

func TestGoalVersionAdvancement(t *testing.T) {
	runGoalVersionAdvancement(t, newTestStore(t).(*dbStore))
}
func TestGoalVersionAdvancementMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runGoalVersionAdvancement(t, db.(*dbStore))
}

func runGoalVersionAdvancement(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Sessions().Create(ctx, &session.Session{ID: "session", UserID: "owner"}))
	must(db.CreateRun(ctx, RunSpec{RunID: "run", SessionID: "session", GoalID: "goal", GoalVersion: 1, StepID: "step1", Status: "pending", Input: "{}", Skills: "[]"}))
	head, err := db.GetGoalHead(ctx, "goal")
	must(err)
	if head.GoalVersion != 1 || head.OriginType != "session" || head.OwnerID != "owner" || head.ActiveRunID != "run" {
		t.Fatalf("unexpected goal head: %+v", head)
	}
	requireV19Error(t, db.CreateRun(ctx, RunSpec{RunID: "stale", SessionID: "session", GoalID: "goal", GoalVersion: 2, Status: "pending", Input: "{}", Skills: "[]"}), ErrActiveRunConflict)

	spec := ExecutionSpec{ExecutionID: "execution", SessionID: "session", RunID: "run", ToolCallID: "call", ApprovalID: "approval", ActorID: "owner", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", CredentialVersion: "version", SpecDigest: "digest", GoalID: "goal", GoalVersion: 1, StepID: "step1"}
	wrong := spec
	wrong.GoalVersion = 2
	requireV19Error(t, db.CreateCanonicalExecution(ctx, wrong, "pending_approval"), ErrGoalVersionConflict)
	wrong = spec
	wrong.StepID = "other"
	requireV19Error(t, db.CreateCanonicalExecution(ctx, wrong, "pending_approval"), ErrGoalVersionConflict)
	must(db.CreateCanonicalExecution(ctx, spec, "pending_approval"))
	claim, err := db.GetCanonicalExecution(ctx, "execution")
	must(err)
	if claim.OriginType != "session" || claim.OriginID != "session" || claim.GoalID != "goal" || claim.GoalVersion != 1 || claim.StepID != "step1" || claim.ApprovalKind != "human" {
		t.Fatalf("execution goal binding lost: %+v", claim.ExecutionSpec)
	}

	approval := ApprovalSpec{ApprovalID: "approval", SessionID: "session", RunID: "run", ActorID: "owner", Proposer: "runtime", SpecDigest: "digest", ExecutionIDs: []string{"execution"}, GoalID: "goal", GoalVersion: 1}
	wrongApproval := approval
	wrongApproval.GoalVersion = 2
	requireV19Error(t, db.CreateApproval(ctx, wrongApproval), ErrGoalVersionConflict)
	must(db.CreateApproval(ctx, approval))
	stored, err := db.GetApproval(ctx, "approval")
	must(err)
	if stored.GoalID != "goal" || stored.GoalVersion != 1 {
		t.Fatal("approval goal binding lost")
	}

	claimed, err := db.ClaimRun(ctx, "runtime", time.Minute)
	must(err)
	if claimed == nil || claimed.GoalID != "goal" || claimed.GoalVersion != 1 || claimed.StepID != "step1" || claimed.RecoveryReason != "" {
		t.Fatalf("claim lost goal binding: %+v", claimed)
	}
	key := func(action string) ExecutionRequestKey {
		return ExecutionRequestKey{Principal: "runtime", Method: "PUT", Path: "/runs/run/checkpoint", Key: action, Fingerprint: action}
	}
	stepChanges := []byte(`[{"stepId":"step1","state":"done"}]`)
	receipt, err := db.WriteRunCheckpointOptions(ctx, key("advance"), claimed.Fence, RunCheckpointInput{ExpectedCursor: 0, Checkpoint: "{}", GoalVersion: 1, StepChanges: stepChanges, EvidenceRefs: []string{"evidence-1"}})
	must(err)
	if receipt.Cursor != 1 {
		t.Fatal("checkpoint did not advance cursor")
	}
	var events int
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM platform_outbox WHERE aggregate_type='goal' AND aggregate_id='goal' AND `type`='goal.updated'").Scan(&events))
	if events != 1 {
		t.Fatalf("step changes outbox events=%d", events)
	}
	_, err = db.WriteRunCheckpointOptions(ctx, key("stale-goal"), claimed.Fence, RunCheckpointInput{ExpectedCursor: 1, Checkpoint: "{}", GoalVersion: 2})
	requireV19Error(t, err, ErrGoalVersionConflict)

	nextCheck := executionNow().Add(time.Minute)
	receipt, err = db.WriteRunCheckpointOptions(ctx, key("observe"), claimed.Fence, RunCheckpointInput{ExpectedCursor: 1, Checkpoint: "{}", WaitReason: "observation", NextCheckAt: &nextCheck, BudgetUsed: intPtr(3)})
	must(err)
	if receipt.Status != "waiting" {
		t.Fatalf("observation wait status=%q", receipt.Status)
	}
	run, err := db.GetRunSnapshot(ctx, "run")
	must(err)
	if run.Status != "waiting" || run.Fence.WorkerID != "" || !run.LeaseUntil.IsZero() {
		t.Fatalf("waiting run retained claim: %+v", run)
	}
	if woken, err := db.WakeDueRuns(ctx, executionNow(), 10); err != nil || woken != 0 {
		t.Fatalf("premature wake=%d err=%v", woken, err)
	}
	if woken, err := db.WakeDueRuns(ctx, nextCheck.Add(time.Second), 10); err != nil || woken != 1 {
		t.Fatalf("due wake=%d err=%v", woken, err)
	}
	if woken, err := db.WakeDueRuns(ctx, nextCheck.Add(time.Second), 10); err != nil || woken != 0 {
		t.Fatalf("duplicate wake=%d err=%v", woken, err)
	}
	resumed, err := db.ClaimRun(ctx, "runtime2", time.Minute)
	must(err)
	if resumed == nil || resumed.Fence.Generation != claimed.Fence.Generation+1 || resumed.BudgetUsed != 3 {
		t.Fatalf("resumed claim=%+v", resumed)
	}
	_, err = db.WriteRunCheckpointOptions(ctx, key("old-worker"), claimed.Fence, RunCheckpointInput{ExpectedCursor: 2, Checkpoint: "{}"})
	requireV19Error(t, err, ErrRunClaimConflict)

	next, err := db.ReviseGoalVersion(ctx, "goal", 1)
	must(err)
	if next != 2 {
		t.Fatalf("revised goal version=%d", next)
	}
	_, err = db.WriteRunCheckpointOptions(ctx, key("old-goal-version"), resumed.Fence, RunCheckpointInput{ExpectedCursor: 2, Checkpoint: "{}", GoalVersion: 1})
	requireV19Error(t, err, ErrGoalVersionConflict)
	requireV19Error(t, db.CreateCanonicalExecution(ctx, spec, "pending_approval"), ErrGoalVersionConflict)
	_, err = db.ReviseGoalVersion(ctx, "goal", 1)
	requireV19Error(t, err, ErrGoalVersionConflict)

	_, err = db.CompleteRunRequest(ctx, ExecutionRequestKey{Principal: "runtime", Method: "POST", Path: "/runs/run/completion", Key: "done", Fingerprint: "done"}, resumed.Fence, 2, "succeeded", "observed", nil)
	must(err)
	head, err = db.GetGoalHead(ctx, "goal")
	must(err)
	if head.ActiveRunID != "" {
		t.Fatalf("completion retained goal active run: %+v", head)
	}
}

func intPtr(value int) *int { return &value }

func TestAutoReadPolicyDecision(t *testing.T) {
	runAutoReadPolicyDecision(t, newTestStore(t).(*dbStore))
}
func TestAutoReadPolicyDecisionMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runAutoReadPolicyDecision(t, db.(*dbStore))
}

func runAutoReadPolicyDecision(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Sessions().Create(ctx, &session.Session{ID: "session", UserID: "owner"}))
	must(db.CreateRun(ctx, RunSpec{RunID: "run", SessionID: "session", Status: "pending", Input: "{}", Skills: "[]"}))
	arguments, target := `{"kind":"Deployment","name":"web"}`, `{"clusterId":"c-1","namespace":"default"}`
	spec := ExecutionSpec{ExecutionID: "execution", SessionID: "session", RunID: "run", ToolCallID: "call", ApprovalID: "decision", ActorID: "owner", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", Arguments: arguments, Target: target, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", CredentialVersion: "version", SpecDigest: "digest", ApprovalKind: "auto_read"}
	if err := db.CreateCanonicalExecution(ctx, spec, "approved"); err == nil {
		t.Fatal("auto read-only execution accepted without a policy decision")
	}
	decision := AutoReadDecision{DecisionID: "decision", ExecutionID: "execution", ActorID: "owner", ToolName: "get_deployment", ToolVersion: "1", ArgumentsDigest: ExecutionFieldDigest(arguments), TargetDigest: ExecutionFieldDigest(target), Policy: AutoReadPolicy, ExpiresAt: executionNow().Add(time.Minute)}
	for _, mutate := range []func(*AutoReadDecision){
		func(d *AutoReadDecision) { d.ExecutionID = "other" },
		func(d *AutoReadDecision) { d.ActorID = "other" },
		func(d *AutoReadDecision) { d.ArgumentsDigest = "other" },
		func(d *AutoReadDecision) { d.TargetDigest = "other" },
		func(d *AutoReadDecision) { d.Policy = "auto_approve_all" },
		func(d *AutoReadDecision) { d.ExpiresAt = executionNow().Add(-time.Second) },
		func(d *AutoReadDecision) { d.ExpiresAt = executionNow().Add(time.Hour) },
	} {
		bad := decision
		mutate(&bad)
		requireV19Error(t, db.CreateAutoReadExecution(ctx, spec, bad), ErrPolicyDecisionInvalid)
	}
	must(db.CreateAutoReadExecution(ctx, spec, decision))
	var approvals int
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_approvals").Scan(&approvals))
	if approvals != 0 {
		t.Fatal("auto read-only decision fabricated a TaskApproval")
	}
	stored, err := db.GetAutoReadDecision(ctx, "decision")
	must(err)
	if stored.Policy != AutoReadPolicy || stored.ExecutionID != "execution" || !stored.ExpiresAt.After(executionNow()) {
		t.Fatalf("stored decision=%+v", stored)
	}
	state, err := db.GetExecutionStartState(ctx, "execution")
	must(err)
	if state.Status != "approved" || state.ApprovalKind != "auto_read" || state.OriginType != "session" || state.OriginID != "session" {
		t.Fatalf("auto read execution state=%+v", state)
	}
	claim, err := db.ClaimCanonicalExecution(ctx, "cluster_tool", "worker", time.Minute)
	must(err)
	if claim == nil || claim.ExecutionID != "execution" || claim.ApprovalKind != "auto_read" {
		t.Fatalf("auto read claim=%+v", claim)
	}
}
