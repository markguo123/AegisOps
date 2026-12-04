package executionworker

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

type checkerFunc func(context.Context, store.CanonicalExecutionClaim) (Authorization, error)

func (fn checkerFunc) CheckStart(ctx context.Context, claim store.CanonicalExecutionClaim) (Authorization, error) {
	return fn(ctx, claim)
}

type dispatchFunc func(context.Context, DispatchRequest) (Outcome, error)

func (fn dispatchFunc) Dispatch(ctx context.Context, request DispatchRequest) (Outcome, error) {
	return fn(ctx, request)
}

func allow(context.Context, store.CanonicalExecutionClaim) (Authorization, error) {
	return Authorization{Allowed: true, TargetLeaseRef: "target-lease"}, nil
}

func fixture(t *testing.T) (Store, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.sqlite")
	ledger, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	if err := ledger.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	canonical := ledger.(Store)
	if err := canonical.CreateCanonicalExecution(t.Context(), store.ExecutionSpec{
		ExecutionID: "job", SessionID: "session", ExecutorType: "cluster_tool", SpecDigest: "digest", Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
	}, "approved"); err != nil {
		t.Fatal(err)
	}
	return canonical, db
}

func build(t *testing.T, ledger Store, name string, checker checkerFunc, dispatch dispatchFunc) *Worker {
	t.Helper()
	worker, err := New(ledger, checker, dispatch, Config{WorkerID: name, ExecutorType: "cluster_tool"})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func TestWorkerLifecycle(t *testing.T) {
	for _, mode := range []string{"success", "denied", "unknown", "retry_result"} {
		t.Run(mode, func(t *testing.T) {
			ledger, db := fixture(t)
			wrapped := &testStore{Store: ledger}
			var calls int
			var authChecked bool
			var dispatchID string
			checker := func(_ context.Context, claim store.CanonicalExecutionClaim) (Authorization, error) {
				if claim.Fence.Generation != 1 || claim.SpecDigest != "digest" {
					t.Fatalf("unexpected claim: %+v", claim.Fence)
				}
				authChecked = true
				return Authorization{Allowed: mode != "denied", TargetLeaseRef: "target-lease"}, nil
			}
			worker := build(t, wrapped, "worker", checker, func(ctx context.Context, request DispatchRequest) (Outcome, error) {
				calls++
				dispatchID = request.Permit.DispatchID
				var status, savedDispatch string
				if err := db.QueryRowContext(ctx, "SELECT status,dispatch_id FROM executions WHERE execution_id='job'").Scan(&status, &savedDispatch); err != nil {
					t.Fatal(err)
				}
				if !authChecked || !request.Permit.ConsumedAt.Valid || status != "running" || savedDispatch != dispatchID || request.Permit.TargetLeaseRef != "target-lease" {
					t.Fatal("dispatch before authorized start")
				}
				if mode == "unknown" {
					return Outcome{}, &net.OpError{Op: "dispatch", Err: errors.New("sensitive transport detail")}
				}
				exitCode := 0
				return Outcome{Confirmed: true, ExitCode: &exitCode, Goal: GoalMet, EvidenceRefs: []string{"evidence-01"}}, nil
			})
			if mode == "retry_result" {
				wrapped.submit = func(ctx context.Context, fence store.ExecutionFence, result store.ExecutionResult) (*store.ExecutionResult, error) {
					return ledger.SubmitExecutionResult(ctx, fence, result)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			worker.wait = func(_ context.Context, delay time.Duration) bool {
				if delay < 200*time.Millisecond {
					return true
				}
				cancel()
				return false
			}
			if err := worker.Run(ctx); err != nil {
				t.Fatal(err)
			}
			var status, reason, savedDispatch, summary string
			var generation int64
			if err := db.QueryRow("SELECT status,COALESCE(status_reason,''),COALESCE(dispatch_id,''),COALESCE(result_summary,''),claim_generation FROM executions WHERE execution_id='job'").Scan(&status, &reason, &savedDispatch, &summary, &generation); err != nil {
				t.Fatal(err)
			}
			if generation != 1 {
				t.Fatalf("generation = %d", generation)
			}
			if mode == "denied" {
				var permits int
				if err := db.QueryRow("SELECT COUNT(*) FROM execution_permits").Scan(&permits); err != nil {
					t.Fatal(err)
				}
				if status != "rejected" || reason != "start_authorization_denied" || calls != 0 || permits != 0 {
					t.Fatalf("rejection: %s %s %d %d", status, reason, calls, permits)
				}
				return
			}
			if calls != 1 || dispatchID == "" || savedDispatch != dispatchID {
				t.Fatalf("dispatch: calls=%d saved=%q", calls, savedDispatch)
			}
			if mode == "unknown" {
				if status != "needs_review" || strings.Contains(summary, "sensitive transport detail") {
					t.Fatalf("unknown: %s %s", status, summary)
				}
			} else if status != "succeeded" || !strings.Contains(summary, `"exitCode":0`) || !strings.Contains(summary, `"goalVerification":"met"`) {
				t.Fatalf("success: %s %s", status, summary)
			}
			if mode == "retry_result" && (len(wrapped.results) != 2 || wrapped.results[0] != wrapped.results[1]) {
				t.Fatalf("result retries: %+v", wrapped.results)
			}
		})
	}
}

type testStore struct {
	Store
	claim   func(context.Context, string, string, time.Duration) (*store.CanonicalExecutionClaim, error)
	submit  func(context.Context, store.ExecutionFence, store.ExecutionResult) (*store.ExecutionResult, error)
	results []store.ExecutionResult
}

func (ledger *testStore) ClaimCanonicalExecution(ctx context.Context, executor, worker string, lease time.Duration) (*store.CanonicalExecutionClaim, error) {
	if ledger.claim != nil {
		return ledger.claim(ctx, executor, worker, lease)
	}
	return ledger.Store.ClaimCanonicalExecution(ctx, executor, worker, lease)
}
func (ledger *testStore) SubmitExecutionResult(ctx context.Context, fence store.ExecutionFence, result store.ExecutionResult) (*store.ExecutionResult, error) {
	if ledger.submit == nil {
		return ledger.Store.SubmitExecutionResult(ctx, fence, result)
	}
	ledger.results = append(ledger.results, result)
	saved, err := ledger.submit(ctx, fence, result)
	if len(ledger.results) == 1 && err == nil {
		return nil, errors.New("lost acknowledgement")
	}
	return saved, err
}

func TestWorkerBackoff(t *testing.T) {
	ledger, db := fixture(t)
	wrapped := &testStore{Store: ledger}
	var claims int
	wrapped.claim = func(ctx context.Context, executor, worker string, lease time.Duration) (*store.CanonicalExecutionClaim, error) {
		claims++
		switch claims {
		case 1, 2:
			return nil, errors.New("database unavailable")
		case 8:
			return nil, store.ErrExecutionClaimConflict
		case 9:
			return ledger.ClaimCanonicalExecution(ctx, executor, worker, lease)
		default:
			return nil, nil
		}
	}
	worker := build(t, wrapped, "worker", allow, func(context.Context, DispatchRequest) (Outcome, error) {
		return Outcome{Confirmed: true, Goal: GoalMet}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	worker.random = func() float64 { return .75 }
	var delays []time.Duration
	worker.wait = func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		if len(delays) == 9 {
			cancel()
			return false
		}
		return true
	}
	if err := worker.Run(ctx); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{1100 * time.Millisecond, 2200 * time.Millisecond, 4400 * time.Millisecond, 8800 * time.Millisecond, 17600 * time.Millisecond, 30 * time.Second, 30 * time.Second, 162500 * time.Microsecond, 1100 * time.Millisecond}
	if !reflect.DeepEqual(delays, want) {
		t.Fatalf("delays = %v; want %v", delays, want)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM executions WHERE execution_id='job'").Scan(&status); err != nil || status != "succeeded" {
		t.Fatalf("execution after claim recovery: %q, %v", status, err)
	}
}

func TestWorkerContinuesAfterResultFailure(t *testing.T) {
	ledger, db := fixture(t)
	wrapped := &testStore{Store: ledger}
	var failedSubmissions int
	wrapped.submit = func(ctx context.Context, fence store.ExecutionFence, result store.ExecutionResult) (*store.ExecutionResult, error) {
		if fence.ExecutionID != "job" {
			return ledger.SubmitExecutionResult(ctx, fence, result)
		}
		failedSubmissions++
		if failedSubmissions == 3 {
			if err := ledger.CreateCanonicalExecution(ctx, store.ExecutionSpec{
				ExecutionID: "next", SessionID: "session", ExecutorType: "cluster_tool", SpecDigest: "digest", Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
			}, "approved"); err != nil {
				t.Fatal(err)
			}
		}
		return nil, errors.New("result write unavailable")
	}
	var dispatches []string
	worker := build(t, wrapped, "worker", allow, func(_ context.Context, request DispatchRequest) (Outcome, error) {
		dispatches = append(dispatches, request.Claim.ExecutionID)
		return Outcome{Confirmed: true, Goal: GoalMet}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	worker.wait = func(_ context.Context, delay time.Duration) bool {
		if delay < 500*time.Millisecond {
			return true
		}
		cancel()
		return false
	}
	if err := worker.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if failedSubmissions != 3 || !reflect.DeepEqual(dispatches, []string{"job", "next"}) {
		t.Fatalf("failed submissions = %d, dispatches = %v", failedSubmissions, dispatches)
	}
	for _, expected := range []struct{ id, status string }{{"job", "running"}, {"next", "succeeded"}} {
		var status string
		if err := db.QueryRow("SELECT status FROM executions WHERE execution_id=?", expected.id).Scan(&status); err != nil || status != expected.status {
			t.Fatalf("execution %s: status = %q, want %q, error = %v", expected.id, status, expected.status, err)
		}
	}
}

func TestWorkerLeaseLost(t *testing.T) {
	ledger, db := fixture(t)
	ready := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	worker := build(t, ledger, "old", func(ctx context.Context, _ store.CanonicalExecutionClaim) (Authorization, error) {
		close(ready)
		<-ctx.Done()
		return Authorization{Allowed: true}, nil
	}, func(context.Context, DispatchRequest) (Outcome, error) {
		return Outcome{}, errors.New("unexpected dispatch")
	})
	renew := make(chan struct{})
	worker.waitForRenewal = func(ctx context.Context, _ time.Time) bool {
		select {
		case <-renew:
			return true
		case <-ctx.Done():
			return false
		}
	}
	claim, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "old", 30*time.Second)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	finished := make(chan error, 1)
	go func() { finished <- worker.execute(ctx, *claim) }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := db.Exec("UPDATE executions SET lease_until=? WHERE execution_id='job'", time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	next, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "new", 30*time.Second)
	if err != nil || next == nil || next.Fence.Generation != 2 {
		t.Fatalf("new claim: %v %v", next, err)
	}
	close(renew)
	if err := <-finished; !errors.Is(err, store.ErrExecutionClaimConflict) {
		t.Fatalf("old execution: %v", err)
	}
	if _, err := ledger.SubmitExecutionResult(ctx, claim.Fence, store.ExecutionResult{ResultID: "stale", Status: "succeeded"}); !errors.Is(err, store.ErrExecutionClaimConflict) {
		t.Fatalf("old result: %v", err)
	}
	var permits int
	if err := db.QueryRow("SELECT COUNT(*) FROM execution_permits").Scan(&permits); err != nil || permits != 0 {
		t.Fatalf("permits: %d %v", permits, err)
	}
}

func TestConcurrentWorkersAndCancellation(t *testing.T) {
	ledger, db := fixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var dispatches atomic.Int32
	dispatch := func(context.Context, DispatchRequest) (Outcome, error) {
		dispatches.Add(1)
		return Outcome{Confirmed: true, Goal: GoalMet}, nil
	}
	finished := make(chan error, 2)
	started := make(chan struct{})
	idle := make(chan struct{}, 2)
	for _, name := range []string{"first", "second"} {
		worker := build(t, ledger, name, allow, dispatch)
		worker.wait = func(ctx context.Context, _ time.Duration) bool {
			idle <- struct{}{}
			<-ctx.Done()
			return false
		}
		go func() { <-started; finished <- worker.Run(ctx) }()
	}
	close(started)
	for range 2 {
		select {
		case <-idle:
		case err := <-finished:
			t.Fatalf("worker exited before reaching idle: %v", err)
		case <-ctx.Done():
			t.Fatal("workers did not reach idle")
		}
	}
	cancel()
	for range 2 {
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
	if dispatches.Load() != 1 {
		t.Fatalf("dispatches = %d", dispatches.Load())
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM executions WHERE status='succeeded' AND claim_generation=1").Scan(&count); err != nil || count != 1 {
		t.Fatalf("completed generation 1: count=%d err=%v", count, err)
	}
}
