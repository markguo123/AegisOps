package executioncontrol

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestProposeAutoReadRequiresServerReadOnlyPolicy(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite("file:executioncontrol-auto-read?mode=memory&cache=shared")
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
	must(db.Sessions().Create(ctx, &session.Session{ID: "session", UserID: "owner"}))
	must(db.(store.TaskRunStore).CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "session", Status: "pending", Input: "{}", Skills: "[]"}))
	service := &Service{Store: db.(Store)}
	spec := store.ExecutionSpec{ExecutionID: "execution", SessionID: "session", RunID: "run", ToolCallID: "call", ApprovalID: "decision", ActorID: "owner", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", Arguments: `{"name":"web"}`, Target: `{"clusterId":"c-1"}`, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", CredentialVersion: "version", SpecDigest: "digest", ApprovalKind: "auto_read"}
	readOnly := ReadOnlyPolicy(func(toolName, toolVersion string, arguments json.RawMessage) bool {
		return toolName == "get_deployment" && toolVersion == "1"
	})
	if err := service.ProposeAutoRead(ctx, readOnly, spec, "decision", time.Minute); err != nil {
		t.Fatal(err)
	}
	decision, err := service.Store.GetAutoReadDecision(ctx, "decision")
	must(err)
	if decision.Policy != store.AutoReadPolicy || decision.ArgumentsDigest != store.ExecutionFieldDigest(spec.Arguments) || decision.TargetDigest != store.ExecutionFieldDigest(spec.Target) {
		t.Fatalf("decision binding=%+v", decision)
	}
	writeSpec := spec
	writeSpec.ExecutionID, writeSpec.ApprovalID, writeSpec.ToolName, writeSpec.ToolCallID = "write-execution", "write-decision", "scale_deployment", "write-call"
	writeSpec.Arguments, writeSpec.SpecDigest = `{"replicas":3}`, "write-digest"
	if err := service.ProposeAutoRead(ctx, readOnly, writeSpec, "write-decision", time.Minute); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("write tool accepted as auto read-only: %v", err)
	}
	forged := spec
	forged.ExecutionID, forged.ApprovalID, forged.ToolCallID = "forged", "forged-decision", "forged-call"
	forged.ApprovalKind = "human"
	if err := service.ProposeAutoRead(ctx, readOnly, forged, "forged-decision", time.Minute); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("non-auto kind accepted: %v", err)
	}
	if _, err := service.Store.GetCanonicalExecution(ctx, "write-execution"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("denied auto read execution persisted: %v", err)
	}
}
