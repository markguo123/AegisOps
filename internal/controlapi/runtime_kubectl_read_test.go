package controlapi

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// TestRuntimeKubectlReadProposal exercises the v3 controlled-read proposal on
// the SQLite fixture: canonical freezing, per-request scope, and deterministic
// rejection of anything that cannot be bounded into a finite request set.
func TestRuntimeKubectlReadProposal(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	db := f.store.(store.Store)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	user, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	must(db.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}))
	must(db.Sessions().Create(ctx, &session.Session{
		ID: "session", UserID: user.ID, Mode: session.ModeCluster, Cluster: "cluster", Namespace: "prod",
		Coverage: json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"prod","Actions":["read"]}]}`),
	}))
	runs := db.(store.TaskRunStore)
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "session", TurnID: "turn", Status: "pending", Input: "{}", Skills: "[]"}))
	authzSvc := authz.New(db)
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authzSvc}
	credentials := e2eCredentials{version: "version", kubeconfig: "apiVersion: v1\nkind: Config\n"}
	f.h.control, err = executioncontrol.NewClusterService(db.(executioncontrol.Store), authzSvc, credentials)
	must(err)
	const principal = "spiffe://test.internal/api/runtime/runtime1"
	leaf, _ := f.issue(t, principal, time.Now().Add(time.Hour))
	_, err = runs.ClaimRun(ctx, holderID(Identity{Principal: principal}), 2*time.Minute)
	must(err)
	send := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/runs/run/executions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-ID", "request")
		req.Header.Set("Idempotency-Key", key)
		req.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf},
			VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
		return perform(f.h, req)
	}
	readBody := func(command string) string {
		raw, err := json.Marshal(map[string]any{"claimGeneration": 1, "toolCallId": "read-call",
			"executionSpec": map[string]any{"toolName": "kubectl", "toolVersion": "3",
				"arguments": map[string]any{"command": command}}})
		must(err)
		return string(raw)
	}

	first := send("read-first", readBody("kubectl get pods -o name"))
	if first.Code != http.StatusOK {
		t.Fatalf("v3 read proposal returned %d: %s", first.Code, first.Body)
	}
	replay := send("read-replay", readBody("kubectl get pods -o name"))
	if replay.Code != http.StatusOK || replay.Body.String() != first.Body.String() {
		t.Fatalf("v3 read proposal replay changed: %d %s / %d %s", replay.Code, replay.Body, first.Code, first.Body)
	}
	var receipt struct{ Data store.RunExecutionProposal }
	must(json.Unmarshal(first.Body.Bytes(), &receipt))
	execution, err := db.(executioncontrol.Store).GetCanonicalExecution(ctx, receipt.Data.ExecutionID)
	must(err)
	if execution.ToolVersion != executionworker.KubectlReadVersion || execution.ApprovalKind != "auto_read" ||
		execution.ActorID != user.ID || execution.SpecDigest != receipt.Data.SpecDigest ||
		!strings.Contains(execution.Target, `"requestSetVersion":1`) || !strings.Contains(execution.Target, `"requests":[`) ||
		!strings.Contains(execution.Target, `"namespace":"prod"`) || !strings.Contains(execution.Arguments, `-n prod`) {
		t.Fatalf("incorrect frozen v3 execution: %+v", execution)
	}

	// A changed command under the same persistent toolCallId is a call identity
	// conflict, never a second execution.
	conflict := send("read-conflict", readBody("kubectl get services -o name"))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("changed command under same toolCallId returned %d: %s", conflict.Code, conflict.Body)
	}

	for _, tc := range []struct {
		name    string
		command string
		key     string
	}{
		{"write", "kubectl delete pod api -n prod", "read-write"},
		{"describe", "kubectl describe pod -n prod", "read-describe"},
		{"secret", "kubectl get secret db -n prod", "read-secret"},
		{"configmap-raw", "kubectl get configmap app -n prod -o yaml", "read-cm"},
		{"unbound-logs", "kubectl logs api -n prod", "read-logs"},
		{"raw", "kubectl get --raw /api/v1/namespaces/prod/pods", "read-raw"},
		{"exec", "kubectl exec -n prod api -- ps -ef", "read-exec"},
		{"out-of-scope", "kubectl get pods -n other", "read-scope"},
		{"unbounded-list", "kubectl get pods --all-namespaces", "read-all"},
		{"empty", " ", "read-empty"},
	} {
		body, err := json.Marshal(map[string]any{"claimGeneration": 1, "toolCallId": "read-" + tc.name,
			"executionSpec": map[string]any{"toolName": "kubectl", "toolVersion": "3",
				"arguments": map[string]any{"command": tc.command}}})
		must(err)
		result := send(tc.key, string(body))
		if result.Code != http.StatusForbidden && result.Code != http.StatusBadRequest {
			t.Errorf("%s command accepted with %d: %s", tc.name, result.Code, result.Body)
		}
	}

	for _, extra := range []map[string]any{
		{"namespace": "prod", "name": "api"},
		{"observationId": "observe"},
	} {
		args := map[string]any{"command": "kubectl get pods -o name"}
		for key, value := range extra {
			args[key] = value
		}
		body, err := json.Marshal(map[string]any{"claimGeneration": 1, "toolCallId": "read-extra",
			"executionSpec": map[string]any{"toolName": "kubectl", "toolVersion": "3", "arguments": args}})
		must(err)
		if result := send("read-extra-"+store.ExecutionFieldDigest(string(body)), string(body)); result.Code != http.StatusBadRequest {
			t.Errorf("v3 read accepted non-command arguments %v: %d %s", extra, result.Code, result.Body)
		}
	}
}

// TestRuntimeKubectlReadDisabled verifies the per-run tool switch is enforced
// before any target access.
func TestRuntimeKubectlReadDisabled(t *testing.T) {
	testRuntimeToolDisabled(t, "kubectl", `{"toolName":"kubectl","toolVersion":"3","arguments":{"command":"kubectl get pods -o name"}}`)
}

func TestRuntimeCanonicalResourceDisableBlocksLegacyProposals(t *testing.T) {
	for _, tc := range []struct{ disabled, spec string }{
		{"get_resource", `{"toolName":"get_pod","toolVersion":"1","arguments":{"namespace":"prod","name":"api"}}`},
		{"get_resource", `{"toolName":"get_deployment","toolVersion":"1","arguments":{"namespace":"prod","name":"api"}}`},
		{"get_resource", `{"toolName":"scale_deployment","toolVersion":"1","arguments":{"namespace":"prod","name":"api","replicas":2,"observationId":"observation"}}`},
		{"get_resource", `{"toolName":"get_events","toolVersion":"1","arguments":{"namespace":"prod","name":"api","observationId":"observation"}}`},
		{"list_resources", `{"toolName":"get_pods","toolVersion":"1","arguments":{"namespace":"prod","name":"api"}}`},
		{"get_pod", `{"toolName":"get_pod","toolVersion":"1","arguments":{"namespace":"prod","name":"api"}}`},
		{"get_pods", `{"toolName":"get_pods","toolVersion":"1","arguments":{"namespace":"prod","name":"api"}}`},
	} {
		t.Run(tc.disabled+tc.spec, func(t *testing.T) { testRuntimeToolDisabled(t, tc.disabled, tc.spec) })
	}
}

func testRuntimeToolDisabled(t *testing.T, disabled, spec string) {
	t.Helper()
	ctx := t.Context()
	f := newFixture(t)
	db := f.store.(store.Store)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	user, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	must(db.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}))
	must(db.Sessions().Create(ctx, &session.Session{
		ID: "session", UserID: user.ID, Mode: session.ModeCluster, Cluster: "cluster", Namespace: "prod",
		Coverage: json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"prod","Actions":["read"]}]}`),
	}))
	runs := db.(store.TaskRunStore)
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "session", TurnID: "turn", Status: "pending",
		Input: `{"disabledTools":["` + disabled + `"]}`, Skills: "[]"}))
	authzSvc := authz.New(db)
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authzSvc}
	f.h.control, err = executioncontrol.NewClusterService(db.(executioncontrol.Store), authzSvc,
		e2eCredentials{version: "version", kubeconfig: "apiVersion: v1\nkind: Config\n"})
	must(err)
	const principal = "spiffe://test.internal/api/runtime/runtime1"
	leaf, _ := f.issue(t, principal, time.Now().Add(time.Hour))
	_, err = runs.ClaimRun(ctx, holderID(Identity{Principal: principal}), 2*time.Minute)
	must(err)
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/runs/run/executions", strings.NewReader(
		`{"claimGeneration":1,"toolCallId":"read-call","executionSpec":`+spec+`}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "request")
	req.Header.Set("Idempotency-Key", "disabled")
	req.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf},
		VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
	if result := perform(f.h, req); result.Code != http.StatusForbidden {
		t.Fatalf("disabled kubectl read returned %d: %s", result.Code, result.Body)
	}
}
