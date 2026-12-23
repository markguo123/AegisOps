package controlapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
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
			Checkpoint map[string]string `json:"checkpoint"`
		} `json:"data"`
	}
	must(json.Unmarshal(result.Body.Bytes(), &read))
	if read.Data.Cursor != 1 || read.Data.Checkpoint["executionId"] != "bound" {
		t.Fatal("checkpoint lost execution binding")
	}
	completion := `{"claimGeneration":1,"expectedCursor":1,"status":"succeeded","summary":"observed"}`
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
