package controlapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStartPermitHTTPRealAuthorities(t *testing.T) {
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
	admin, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	must(db.Users().Create(ctx, &store.User{ID: "actor", Username: "actor", RoleID: admin.RoleID, Status: "active"}))
	must(db.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}))
	cipher, err := cluster.NewCipher(bytes.Repeat([]byte{3}, 32))
	must(err)
	encrypted, err := cipher.Encrypt([]byte("test-only embedded credential fixture"))
	must(err)
	credential := &store.Credential{ID: "credential", ClusterID: "cluster", KubeconfigSecret: encrypted}
	must(db.Credentials().Create(ctx, credential))
	clusters := cluster.New(db.Clusters(), db.Credentials(), cipher)
	version, err := clusters.ExecutionVersion(ctx, "cluster")
	must(err)
	tasks := db.(store.TaskRunStore)
	approvals := db.(store.TaskApprovalStore)
	must(tasks.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: "actor", Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(tasks.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}))
	spec := store.ExecutionSpec{ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "tool", ActorID: "actor", ApprovalID: "approval", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", SpecDigest: "digest", CredentialVersion: version, Arguments: "{}", Target: `{"clusterId":"cluster","namespace":"prod","kind":"Deployment","group":"apps","resource":"deployments","name":"api"}`, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}
	must(f.store.CreateCanonicalExecution(ctx, spec, "pending_approval"))
	must(approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: "approval", TaskID: "task", RunID: "run", Proposer: "runtime", ActorID: "actor", SpecDigest: "digest", ExecutionIDs: []string{"execution"}}))
	must(approvals.DecideApproval(ctx, "approval", 1, "approve", "actor"))
	service, err := executioncontrol.NewClusterService(db.(executioncontrol.Store), authz.New(db), clusters)
	must(err)
	f.h.control = service
	result := perform(f.h, f.request(claimBody, "claim", "/internal/v1/executions/claims"))
	if result.Code != 200 {
		t.Fatalf("%d %s", result.Code, result.Body)
	}
	body := `{"claimGeneration":1,"specDigest":"digest"}`
	path := "/internal/v1/executions/execution/start-permits"
	result = perform(f.h, f.request(body, "permit", path))
	if result.Code != 200 {
		t.Fatalf("%d %s", result.Code, result.Body)
	}
	original := result.Body.String()
	result = perform(f.h, f.request(body, "permit", path))
	if result.Code != 200 || result.Body.String() != original {
		t.Fatal("lost response changed permit")
	}
	var receipt struct {
		Data struct {
			PermitID string `json:"permitId"`
			Lease    string `json:"targetLeaseRef"`
		} `json:"data"`
	}
	must(json.Unmarshal(result.Body.Bytes(), &receipt))
	lease, err := db.(store.TargetAccessLeaseStore).GetTargetAccessLease(ctx, receipt.Data.Lease)
	must(err)
	if lease.ExecutionID != "execution" {
		t.Fatal("permit target lease unbound")
	}
	gatewayLeaf, _ := f.issue(t, "spiffe://test.internal/api/gateway/gateway1", time.Now().Add(time.Hour))
	authorize := func(body string, gateway bool) int {
		r := f.request(body, "authorize", "/internal/v1/access-leases/"+receipt.Data.Lease+"/authorize")
		if gateway {
			r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{gatewayLeaf}, VerifiedChains: [][]*x509.Certificate{{gatewayLeaf, f.ca}}}
		}
		return perform(f.h, r).Code
	}
	accessBody := `{"executionId":"execution","claimGeneration":1,"specDigest":"digest","clusterId":"cluster","group":"apps","resource":"deployments","namespace":"prod","name":"api","verb":"get"}`
	if got := authorize(accessBody, true); got != 200 {
		t.Fatalf("Gateway authorization: %d", got)
	}
	if got := authorize(accessBody, false); got != 403 {
		t.Fatalf("executor used Gateway authority route: %d", got)
	}
	for _, changed := range []string{strings.Replace(accessBody, `"name":"api"`, `"name":"other"`, 1), strings.Replace(accessBody, `"verb":"get"`, `"verb":"update"`, 1), strings.Replace(accessBody, `"claimGeneration":1`, `"claimGeneration":2`, 1)} {
		if got := authorize(changed, true); got != 403 && got != 409 {
			t.Fatalf("altered target authorized: %d", got)
		}
	}
	// A fresh request after credential rotation must fail before signing a permit.
	credential.KubeconfigSecret += "-rotated"
	must(db.Credentials().Update(ctx, credential))
	result = perform(f.h, f.request(body, "rotated", path))
	if result.Code != 403 {
		t.Fatal("rotated credentials issued start permit")
	}
	if got := authorize(accessBody, true); got != 403 {
		t.Fatalf("rotated target credential authorized: %d", got)
	}
	credential.KubeconfigSecret = encrypted
	must(db.Credentials().Update(ctx, credential))
	consumePath := "/internal/v1/start-permits/" + receipt.Data.PermitID + "/consume"
	consumeBody := `{"executionId":"execution","claimGeneration":1,"specDigest":"digest","dispatchId":"dispatch"}`
	result = perform(f.h, f.request(consumeBody, "consume", consumePath))
	if result.Code != 200 {
		t.Fatalf("consume: %d %s", result.Code, result.Body)
	}
	consumed := result.Body.String()
	result = perform(f.h, f.request(consumeBody, "consume", consumePath))
	if result.Code != 200 || result.Body.String() != consumed {
		t.Fatal("consumption replay changed dispatch")
	}
	startedBody := `{"claimGeneration":1,"permitId":"` + receipt.Data.PermitID + `","dispatchId":"dispatch"}`
	startedPath := "/internal/v1/executions/execution/started"
	result = perform(f.h, f.request(startedBody, "started", startedPath))
	if result.Code != 200 {
		t.Fatalf("started: %d %s", result.Code, result.Body)
	}
	started := result.Body.String()
	result = perform(f.h, f.request(startedBody, "started", startedPath))
	if result.Code != 200 || result.Body.String() != started {
		t.Fatal("started replay changed state")
	}
	wrong := `{"executionId":"execution","claimGeneration":1,"specDigest":"digest","dispatchId":"another"}`
	result = perform(f.h, f.request(wrong, "another-consume", consumePath))
	if result.Code != 409 {
		t.Fatalf("permit consumed by another dispatch: %d %s", result.Code, result.Body)
	}
	must(db.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(ctx, receipt.Data.Lease, "revoked"))
	if got := authorize(accessBody, true); got != 403 {
		t.Fatalf("same request replay bypassed revocation: %d", got)
	}
	// Losing access never prevents the owning executor from reporting that an
	// already dispatched operation is unknown. Reporting grants no new access.
	resultPath := "/internal/v1/executions/execution/results"
	resultBody := `{"claimGeneration":1,"resultId":"dispatch-result","status":"needs_review","summary":{"submissionStatus":"unknown","password":"test-only-sensitive-value"},"evidenceRefs":["evidence1"]}`
	server := httptest.NewUnstartedServer(f.h)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	server.StartTLS()
	defer server.Close()
	httpClient := server.Client()
	httpClient.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{f.leaf.Raw, f.ca.Raw}, PrivateKey: f.clientKey}}
	wire, err := controlclient.New(server.URL, httpClient)
	must(err)
	largeSummary, _ := json.Marshal(map[string]string{"submissionStatus": "unknown", "password": strings.Repeat("测试<&>", 6000)})
	must(wire.Result(ctx, "large-wire-result", "execution", controlclient.Result{Generation: 1, ID: "dispatch-result", Status: "needs_review", Summary: largeSummary, EvidenceRefs: []string{"evidence1"}}))
	for _, size := range []int{(32 << 10) - 1, (32 << 10) + 1, 512 << 10, (512 << 10) + 1} {
		padded := resultBody + strings.Repeat(" ", size-len(resultBody))
		got := perform(f.h, f.request(padded, "size-"+strconv.Itoa(size), resultPath))
		want := 200
		if size > 512<<10 {
			want = 413
		}
		if got.Code != want {
			t.Fatalf("result envelope size %d: %d, want %d", size, got.Code, want)
		}
	}
	// A normal structured scan can exceed the generic 32 KiB control limit.
	// JSON whitespace keeps the immutable result identical for the replay checks.
	largeResult := strings.Replace(resultBody, `"summary":`, `"summary":`+strings.Repeat(" ", 40<<10), 1)
	result = perform(f.h, f.request(largeResult, "large-result", resultPath))
	if result.Code != 200 {
		t.Fatalf("large structured result: %d %s", result.Code, result.Body)
	}
	result = perform(f.h, f.request(resultBody, "result", resultPath))
	if result.Code != 200 {
		t.Fatalf("unknown result: %d %s", result.Code, result.Body)
	}
	firstResult := result.Body.String()
	for _, key := range []string{"result", "result-other-key"} {
		result = perform(f.h, f.request(resultBody, key, resultPath))
		if result.Code != 200 || result.Body.String() != firstResult {
			t.Fatal("lost result response changed outcome")
		}
	}
	result = perform(f.h, f.request(strings.Replace(resultBody, `"needs_review"`, `"succeeded"`, 1), "changed-result", resultPath))
	if result.Code != 409 {
		t.Fatalf("resultId content replacement accepted: %d", result.Code)
	}
	snapshot, err := service.Store.GetCanonicalExecution(ctx, "execution")
	must(err)
	if snapshot.PreviousStatus != "needs_review" || snapshot.DispatchID != "dispatch" {
		t.Fatal("unknown result lost dispatch attribution")
	}
	stored, err := db.(store.CanonicalExecutionStore).SubmitExecutionResult(ctx, snapshot.Fence, store.ExecutionResult{ResultID: "dispatch-result", Status: "needs_review", Summary: `{"password":"[REDACTED]","submissionStatus":"unknown"}`, EvidenceRefs: `["evidence1"]`})
	must(err)
	if strings.Contains(stored.Summary, "test-only-sensitive-value") {
		t.Fatal("result summary persisted sensitive content")
	}
	result = perform(f.h, f.request(body, "redispatch", path))
	if result.Code != 403 && result.Code != 409 {
		t.Fatalf("unknown execution got new permit: %d", result.Code)
	}
}
