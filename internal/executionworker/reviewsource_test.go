package executionworker

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestStoreStartReviewSource(t *testing.T) {
	for _, tc := range []struct {
		name, query                      string
		args                             []any
		valid, noResolver, resolverError bool
		want                             StartReview
	}{
		{name: "valid", valid: true},
		{name: "nil resolver", noResolver: true},
		{name: "resolver error", resolverError: true},
		{name: "pending", query: "UPDATE task_approvals SET status='pending'"},
		{name: "rejected", query: "UPDATE task_approvals SET status='rejected'"},
		{name: "superseded", query: "UPDATE task_approvals SET status='superseded'"},
		{name: "expired status", query: "UPDATE task_approvals SET status='expired'"},
		{name: "elapsed approval", query: "UPDATE task_approvals SET expires_at=?", args: []any{time.Now().Add(-time.Hour)}},
		{name: "execution outside approval", query: "UPDATE task_approvals SET execution_ids=?", args: []any{`["other"]`}},
		{name: "approval digest", query: "UPDATE task_approvals SET spec_digest='other'"},
		{name: "approval actor", query: "UPDATE task_approvals SET actor_id='other'"},
		{name: "approval task", query: "UPDATE task_approvals SET task_id='other'"},
		{name: "approval run", query: "UPDATE task_approvals SET run_id='other'"},
		{name: "missing approval", query: "DELETE FROM task_approvals"},
		{name: "old generation", query: "UPDATE executions SET claim_generation=claim_generation+1", want: StartReview{ActorActive: true, ApprovalValid: true}},
		{name: "worker mismatch", query: "UPDATE executions SET claimed_by='other'", want: StartReview{ActorActive: true, ApprovalValid: true}},
		{name: "lease expired", query: "UPDATE executions SET lease_until=?", args: []any{time.Now().Add(-time.Hour)}, want: StartReview{ActorActive: true, ApprovalValid: true}},
		{name: "not claimed", query: "UPDATE executions SET status='approved'", want: StartReview{ActorActive: true, ApprovalValid: true}},
		{name: "canceling", query: "UPDATE executions SET status='canceling'", want: StartReview{ActorActive: true, ApprovalValid: true, CancelRequested: true}},
		{name: "canceled", query: "UPDATE executions SET status='canceled'", want: StartReview{ActorActive: true, ApprovalValid: true, CancelRequested: true}},
		{name: "disabled", query: "UPDATE users SET status='disabled' WHERE id='actor'", want: StartReview{ClaimCurrent: true, ApprovalValid: true}},
		{name: "missing actor", query: "DELETE FROM users WHERE id='actor'", want: StartReview{ClaimCurrent: true, ApprovalValid: true}},
		{name: "rotated credential", query: "UPDATE executions SET credential_version='rotated'", want: StartReview{ClaimCurrent: true, ApprovalValid: true, ActorActive: true, CredentialVersion: "rotated"}},
		{name: "persisted digest changed", query: "UPDATE executions SET spec_digest='other'", want: StartReview{ClaimCurrent: true, ApprovalValid: true, ActorActive: true, SpecDigest: "other"}},
		{name: "missing execution", query: "DELETE FROM executions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dsn := "file:reviewsource?mode=memory&cache=shared"
			db, err := store.OpenSQLite(dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(db.Migrate(ctx))
			tasks := db.(store.TaskRunStore)
			executions := db.(store.CanonicalExecutionStore)
			approvals := db.(store.TaskApprovalStore)
			must(db.Users().Create(ctx, &store.User{ID: "actor", Username: "actor", Status: "active"}))
			must(tasks.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: "actor", Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
			must(tasks.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}))
			spec := scaleClaim().ExecutionSpec
			spec.TaskID, spec.RunID = "task", "run"
			must(executions.CreateCanonicalExecution(ctx, spec, "pending_approval"))
			must(approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: spec.ApprovalID, TaskID: spec.TaskID, RunID: spec.RunID, Proposer: "runtime", ActorID: spec.ActorID, SpecDigest: spec.SpecDigest, ExecutionIDs: []string{spec.ExecutionID}}))
			must(approvals.DecideApproval(ctx, spec.ApprovalID, 1, "approve", "approver"))
			claim, err := executions.ClaimCanonicalExecution(ctx, spec.ExecutorType, "worker", time.Hour)
			must(err)
			if claim == nil {
				t.Fatal("missing claim")
			}
			if tc.query != "" {
				raw, err := sql.Open("sqlite", dsn)
				must(err)
				t.Cleanup(func() { raw.Close() })
				_, err = raw.ExecContext(ctx, tc.query, tc.args...)
				must(err)
			}
			resolverErr := errors.New("resolver unavailable")
			source := StoreStartReviewSource{Store: db.(startReviewStore)}
			if !tc.noResolver {
				source.ResolveTargetLease = func(_ context.Context, input store.CanonicalExecutionClaim) (string, error) {
					if input != *claim {
						t.Fatalf("resolver received wrong claim: %+v", input)
					}
					if tc.resolverError {
						return "", resolverErr
					}
					if !tc.valid {
						t.Fatal("resolver called for denied review")
					}
					return "lease", nil
				}
			}
			want := tc.want
			switch {
			case tc.valid, tc.noResolver:
				want = StartReview{ClaimCurrent: true, ApprovalValid: true, ActorActive: true}
				if tc.valid {
					want.TargetLeaseRef = "lease"
				}
			case tc.name != "missing execution" && !tc.resolverError && want == (StartReview{}):
				want = StartReview{ClaimCurrent: true, ActorActive: true}
			}
			if tc.name != "missing execution" && !tc.resolverError {
				if want.CredentialVersion == "" {
					want.CredentialVersion = spec.CredentialVersion
				}
				if want.SpecDigest == "" {
					want.SpecDigest = spec.SpecDigest
				}
			}
			review, err := source.ReviewStart(ctx, *claim)
			if review != want || errors.Is(err, resolverErr) != tc.resolverError || (err != nil && !tc.resolverError) {
				t.Fatalf("review = %+v, %v; want %+v", review, err, want)
			}
			checker := ClusterAuthorizationChecker{Source: source, Authorizer: authorizeFunc(func(context.Context, string, authz.Target) error {
				if !tc.valid {
					t.Fatal("authorizer called for denied review")
				}
				return nil
			})}
			result, err := checker.CheckStart(ctx, *claim)
			if result.Allowed != tc.valid || result.TargetLeaseRef != want.TargetLeaseRef || errors.Is(err, resolverErr) != tc.resolverError || (err != nil && !tc.resolverError) {
				t.Fatalf("authorization = %+v, %v", result, err)
			}
		})
	}
}

func TestStoreStartReviewAutoReadDecision(t *testing.T) {
	ctx := context.Background()
	dsn := "file:reviewsource-auto-read?mode=memory&cache=shared"
	db, err := store.OpenSQLite(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Migrate(ctx))
	must(db.Users().Create(ctx, &store.User{ID: "actor", Username: "actor", Status: "active"}))
	tasks := db.(store.TaskRunStore)
	must(tasks.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: "actor", Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(tasks.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", GoalID: "goal", GoalVersion: 1, Status: "pending", Input: "{}", Skills: "[]"}))
	spec := scaleClaim().ExecutionSpec
	spec.TaskID, spec.RunID, spec.GoalID, spec.GoalVersion = "task", "run", "goal", 1
	spec.ApprovalKind, spec.ApprovalID = "auto_read", "decision"
	decision := store.AutoReadDecision{DecisionID: "decision", ExecutionID: spec.ExecutionID, ActorID: spec.ActorID, ToolName: spec.ToolName, ToolVersion: spec.ToolVersion,
		ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target), Policy: store.AutoReadPolicy, ExpiresAt: time.Now().UTC().Add(time.Minute)}
	must(db.(interface {
		CreateAutoReadExecution(context.Context, store.ExecutionSpec, store.AutoReadDecision) error
	}).CreateAutoReadExecution(ctx, spec, decision))
	claim, err := db.(store.CanonicalExecutionStore).ClaimCanonicalExecution(ctx, spec.ExecutorType, "worker", time.Hour)
	must(err)
	if claim == nil {
		t.Fatal("missing auto read claim")
	}
	review, err := StoreStartReviewSource{Store: db.(startReviewStore)}.ReviewStart(ctx, *claim)
	must(err)
	if !review.ClaimCurrent || !review.ApprovalValid || !review.ActorActive {
		t.Fatalf("auto read review denied: %+v", review)
	}
	raw, err := sql.Open("sqlite", dsn)
	must(err)
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.ExecContext(ctx, "UPDATE auto_read_decisions SET expires_at=?", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	review, err = StoreStartReviewSource{Store: db.(startReviewStore)}.ReviewStart(ctx, *claim)
	must(err)
	if review.ApprovalValid {
		t.Fatal("expired auto read decision accepted")
	}
	if _, err := raw.ExecContext(ctx, "UPDATE auto_read_decisions SET expires_at=?", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.(interface {
		ReviseGoalVersion(context.Context, string, int64) (int64, error)
	}).ReviseGoalVersion(ctx, "goal", 1); err != nil {
		t.Fatal(err)
	}
	review, err = StoreStartReviewSource{Store: db.(startReviewStore)}.ReviewStart(ctx, *claim)
	must(err)
	if review.ApprovalValid || !review.ActorActive {
		t.Fatalf("revised goal accepted old execution: %+v", review)
	}
}
