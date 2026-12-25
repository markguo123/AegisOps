package controlapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestRuntimeHTTPCheckpointAndCompletion(t *testing.T) {
	f := newFixture(t)
	db := f.store.(store.Store)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	actor, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	runs := db.(store.TaskRunStore)
	must(runs.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: actor.ID, Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: `{"goal":"inspect"}`, Skills: "[]"}))
	must(runs.SetActiveRun(ctx, "task", "run", 1))
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authz.New(db)}
	leaf, _ := f.issue(t, "spiffe://test.internal/api/runtime/runtime1", time.Now().Add(time.Hour))
	call := func(method, path, key, body string) *http.Request {
		r := f.request(body, key, path)
		r.Method = method
		r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
		return r
	}
	result := perform(f.h, call("POST", "/internal/v1/runs/claims", "claim", `{"workerId":"runtime1","capabilities":["agent.v1"],"waitSeconds":0}`))
	if result.Code != 200 {
		t.Fatalf("claim %d %s", result.Code, result.Body)
	}
	claim := result.Body.String()
	result = perform(f.h, call("POST", "/internal/v1/runs/claims", "claim", `{"workerId":"runtime1","capabilities":["agent.v1"],"waitSeconds":0}`))
	if result.Code != 200 || result.Body.String() != claim {
		t.Fatal("claim receipt changed")
	}
	checkpoint := `{"claimGeneration":1,"expectedCursor":0,"checkpoint":{"stage":"observing","executionId":"bound"}}`
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "write", checkpoint))
	if result.Code != 200 {
		t.Fatalf("checkpoint %d %s", result.Code, result.Body)
	}
	written := result.Body.String()
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "write", checkpoint))
	if result.Code != 200 || result.Body.String() != written {
		t.Fatal("checkpoint replay advanced cursor")
	}
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "stale", checkpoint))
	if result.Code != 409 {
		t.Fatalf("stale checkpoint accepted: %d", result.Code)
	}
	result = perform(f.h, call("GET", "/internal/v1/runs/run/checkpoint?claimGeneration=1", "read", ""))
	if result.Code != 200 {
		t.Fatalf("read %d %s", result.Code, result.Body)
	}
	var read struct {
		Data struct {
			Cursor     int64             `json:"cursor"`
			Revision   int64             `json:"revision"`
			Checkpoint map[string]string `json:"checkpoint"`
		} `json:"data"`
	}
	must(json.Unmarshal(result.Body.Bytes(), &read))
	if read.Data.Cursor != 1 || read.Data.Checkpoint["executionId"] != "bound" {
		t.Fatal("checkpoint lost execution binding")
	}
	staleRevision := fmt.Sprintf(`{"claimGeneration":1,"expectedCursor":1,"expectedRevision":%d,"checkpoint":{}}`, read.Data.Revision-1)
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "stale-revision", staleRevision))
	if result.Code != 409 {
		t.Fatalf("checkpoint with current cursor and stale revision: %d %s", result.Code, result.Body)
	}
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "zero-revision", `{"claimGeneration":1,"expectedCursor":1,"expectedRevision":0,"checkpoint":{}}`))
	if result.Code != 400 {
		t.Fatalf("checkpoint with explicit zero revision: %d %s", result.Code, result.Body)
	}
	currentRevision := fmt.Sprintf(`{"claimGeneration":1,"commandId":"advance","expectedCursor":1,"expectedRevision":%d,"checkpoint":{}}`, read.Data.Revision)
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "advance", currentRevision))
	if result.Code != 200 {
		t.Fatalf("checkpoint with current revision: %d %s", result.Code, result.Body)
	}
	advanced := result.Body.String()
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "retry-current-revision", currentRevision))
	if result.Code != 400 {
		t.Fatal("checkpoint accepted a different idempotency key for the same command")
	}
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "advance", currentRevision))
	if result.Code != 200 || result.Body.String() != advanced {
		t.Fatal("checkpoint command replay changed its receipt")
	}
	mismatched := `{"claimGeneration":1,"commandId":"advance","expectedCursor":2,"checkpoint":{"stage":"changed"}}`
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "advance", mismatched))
	if result.Code != 409 || !strings.Contains(result.Body.String(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("changed command payload: %d %s", result.Code, result.Body)
	}
	completion := `{"claimGeneration":1,"expectedCursor":2,"status":"succeeded","summary":"observed"}`
	result = perform(f.h, call("POST", "/internal/v1/runs/run/completion", "complete", completion))
	if result.Code != 200 {
		t.Fatalf("complete %d %s", result.Code, result.Body)
	}
	completed := result.Body.String()
	result = perform(f.h, call("POST", "/internal/v1/runs/run/completion", "complete", completion))
	if result.Code != 200 || result.Body.String() != completed {
		t.Fatal("completion receipt changed")
	}
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "late", `{"claimGeneration":1,"expectedCursor":1,"checkpoint":{}}`))
	if result.Code != 409 {
		t.Fatal("terminal run accepted checkpoint")
	}
}

func TestRuntimeHTTPGoalVersionAndObservationWait(t *testing.T) {
	f := newFixture(t)
	db := f.store.(store.Store)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	actor, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	runs := db.(store.TaskRunStore)
	must(runs.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: actor.ID, Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", GoalID: "goal", GoalVersion: 1, StepID: "step1", Status: "pending", Input: "{}", Skills: "[]"}))
	must(runs.SetActiveRun(ctx, "task", "run", 1))
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authz.New(db)}
	leaf, _ := f.issue(t, "spiffe://test.internal/api/runtime/runtime1", time.Now().Add(time.Hour))
	call := func(method, path, key, body string) *http.Request {
		r := f.request(body, key, path)
		r.Method = method
		r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
		return r
	}
	result := perform(f.h, call("POST", "/internal/v1/runs/claims", "claim", `{"workerId":"runtime1","capabilities":["agent.v1"],"waitSeconds":0}`))
	if result.Code != 200 {
		t.Fatalf("claim %d %s", result.Code, result.Body)
	}
	var claimed struct {
		Data struct {
			GoalID      string `json:"goalId"`
			GoalVersion int64  `json:"goalVersion"`
			StepID      string `json:"stepId"`
		} `json:"data"`
	}
	must(json.Unmarshal(result.Body.Bytes(), &claimed))
	if claimed.Data.GoalID != "goal" || claimed.Data.GoalVersion != 1 || claimed.Data.StepID != "step1" {
		t.Fatalf("claim lost goal binding: %s", result.Body)
	}
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "stale-goal", `{"claimGeneration":1,"expectedCursor":0,"goalVersion":2,"checkpoint":{}}`))
	if result.Code != 409 {
		t.Fatalf("stale goal version accepted: %d %s", result.Code, result.Body)
	}
	nextCheck := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	observe := fmt.Sprintf(`{"claimGeneration":1,"expectedCursor":0,"goalVersion":1,"stepChanges":[{"stepId":"step1","state":"waiting"}],"waitReason":"observation","nextCheckAt":%q,"budgetUsed":2,"checkpoint":{}}`, nextCheck)
	result = perform(f.h, call("PUT", "/internal/v1/runs/run/checkpoint", "observe", observe))
	if result.Code != 200 || !strings.Contains(result.Body.String(), `"status":"waiting"`) {
		t.Fatalf("observation wait %d %s", result.Code, result.Body)
	}
	result = perform(f.h, call("POST", "/internal/v1/runs/claims", "claim-empty", `{"workerId":"runtime1","capabilities":["agent.v1"],"waitSeconds":0}`))
	if result.Code != 204 {
		t.Fatalf("waiting run claimed before observation: %d %s", result.Code, result.Body)
	}
	woken, err := db.(interface {
		WakeDueRuns(context.Context, time.Time, int) (int, error)
	}).WakeDueRuns(ctx, time.Now().UTC().Add(2*time.Minute), 10)
	must(err)
	if woken != 1 {
		t.Fatalf("due observation wake=%d", woken)
	}
	result = perform(f.h, call("POST", "/internal/v1/runs/claims", "claim-resumed", `{"workerId":"runtime1","capabilities":["agent.v1"],"waitSeconds":0}`))
	if result.Code != 200 || !strings.Contains(result.Body.String(), `"claimGeneration":2`) || !strings.Contains(result.Body.String(), `"budgetUsed":2`) {
		t.Fatalf("resumed claim %d %s", result.Code, result.Body)
	}
}
