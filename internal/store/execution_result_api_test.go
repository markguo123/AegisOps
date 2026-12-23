package store

import (
	"context"
	"reflect"
	"testing"
)

func TestExecutionResultAPIRequests(t *testing.T) {
	runExecutionResultAPIRequests(t, newTestStore(t).(*dbStore))
}
func TestExecutionResultAPIRequestsMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runExecutionResultAPIRequests(t, db.(*dbStore))
}
func runExecutionResultAPIRequests(t *testing.T, db *dbStore) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	createV19Execution(t, db, "execution", "cluster_tool")
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	_, err := db.IssueExecutionPermit(ctx, claim.Fence, "permit", claim.SpecDigest, "lease")
	must(err)
	_, err = db.ConsumeExecutionPermit(ctx, claim.Fence, "permit", "dispatch")
	must(err)
	must(db.StartCanonicalExecution(ctx, claim.Fence, "permit", "dispatch", "", ""))
	key := ExecutionRequestKey{Principal: "worker", Path: "/executions/execution/results", Key: "result", Fingerprint: "result"}
	input := ExecutionResult{ResultID: "result", Status: "needs_review", Summary: `{"submissionStatus":"unknown"}`, EvidenceRefs: `["evidence1"]`}
	first, err := db.SubmitExecutionResultRequest(ctx, key, claim.Fence, input)
	must(err)
	for _, requestKey := range []string{"result", "other-transport-key"} {
		key.Key = requestKey
		replay, err := db.SubmitExecutionResultRequest(ctx, key, claim.Fence, input)
		must(err)
		if !reflect.DeepEqual(first, replay) {
			t.Fatal("result replay changed receipt")
		}
	}
	var events, results int
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM platform_outbox WHERE aggregate_id='execution' AND type='execution.result'").Scan(&events))
	must(db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM execution_results WHERE execution_id='execution'").Scan(&results))
	if events != 1 || results != 1 {
		t.Fatalf("duplicate result facts results=%d events=%d", results, events)
	}
	wrong := claim.Fence
	wrong.Generation++
	key.Key = "wrong-holder"
	_, err = db.SubmitExecutionResultRequest(ctx, key, wrong, input)
	requireV19Error(t, err, ErrExecutionClaimConflict)
	key.Key = "changed-result"
	input.Status = "succeeded"
	_, err = db.SubmitExecutionResultRequest(ctx, key, claim.Fence, input)
	requireV19Error(t, err, ErrExecutionResultConflict)
}
