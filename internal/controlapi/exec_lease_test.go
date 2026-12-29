package controlapi

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
)

type fixedVersions string

func (v fixedVersions) ExecutionVersion(context.Context, string) (string, error) {
	return string(v), nil
}

type allowCluster struct{}

func (allowCluster) Authorize(context.Context, string, authz.Target) error { return nil }

func execClaimTarget(argv []string) string {
	return `{"clusterId":"cluster","namespace":"prod","kind":"Pod","group":"","resource":"pods","name":"api","uid":"pod-uid","container":"app","podUid":"pod-uid","containerId":"containerd://1","argvDigest":"` + cmdplan.ArgvDigest(argv) + `"}`
}

func (f *fixture) register(t *testing.T, certs ...*x509.Certificate) store.WorkloadIdentityStore {
	t.Helper()
	registry := f.store.(store.WorkloadIdentityStore)
	for _, cert := range certs {
		id := fingerprint(cert.Raw)
		if active, err := registry.WorkloadCertificateActive(context.Background(), id); err == nil && active {
			continue
		}
		hash := sha256.Sum256([]byte(id))
		bootstrap := hex.EncodeToString(hash[:])
		if err := registry.CreateWorkloadEnrollment(context.Background(), store.WorkloadEnrollment{ID: id, Principal: cert.URIs[0].String(), BootstrapHash: bootstrap, BootstrapExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := registry.RegisterWorkloadCertificate(context.Background(), store.WorkloadCertificate{Fingerprint: id, EnrollmentID: id, ExpiresAt: cert.NotAfter}, bootstrap, ""); err != nil {
			t.Fatal(err)
		}
	}
	f.h.active = registry.WorkloadCertificateActive
	return registry
}

func TestExecLeaseAuthorizeHTTP(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	db := f.store.(store.Store)
	if err := auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"); err != nil {
		t.Fatal(err)
	}
	actor, err := db.Users().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	tasks := db.(store.TaskRunStore)
	if err := tasks.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: actor.ID, Status: "pending", CompletionCriteria: "[]", Scope: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := tasks.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateCanonicalExecution(ctx, store.ExecutionSpec{ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "call", ActorID: actor.ID, ApprovalID: "approval", ExecutorType: "cluster_tool", ToolName: executionworker.KubectlToolName, ToolVersion: "1", SpecDigest: "digest", CredentialVersion: "version", Arguments: `{"command":"kubectl -n prod exec api -c app -- ps -ef"}`, Target: execClaimTarget([]string{"ps", "-ef"}), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}, "pending_approval"); err != nil {
		t.Fatal(err)
	}
	approvals := db.(store.TaskApprovalStore)
	if err := approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: "approval", TaskID: "task", RunID: "run", Proposer: "runtime", ActorID: actor.ID, SpecDigest: "digest", ExecutionIDs: []string{"execution"}}); err != nil {
		t.Fatal(err)
	}
	if err := approvals.DecideApproval(ctx, "approval", 1, "approve", actor.ID); err != nil {
		t.Fatal(err)
	}
	versions := fixedVersions("version")
	resolver := executionworker.ClusterLeaseResolver{Store: db.(store.TargetAccessLeaseStore), Authorizer: allowCluster{}, Credentials: versions}
	f.h.control = &executioncontrol.Service{Store: db.(executioncontrol.Store), Versions: versions, Checker: executionworker.ClusterAuthorizationChecker{Source: executionworker.StoreStartReviewSource{Store: db.(executioncontrol.Store), ResolveTargetLease: resolver.Resolve}, Authorizer: allowCluster{}}}

	claimBody := `{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"kubectl","toolVersion":"1"}],"waitSeconds":0}`
	if result := perform(f.h, f.request(claimBody, "claim", "/internal/v1/executions/claims")); result.Code != 200 {
		t.Fatalf("claim: %d %s", result.Code, result.Body)
	}
	result := perform(f.h, f.request(`{"claimGeneration":1,"specDigest":"digest"}`, "permit", "/internal/v1/executions/execution/start-permits"))
	if result.Code != 200 {
		t.Fatalf("permit: %d %s", result.Code, result.Body)
	}
	var issued struct {
		Data struct {
			LeaseID string `json:"targetLeaseRef"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &issued); err != nil || issued.Data.LeaseID == "" {
		t.Fatalf("exec lease: %v %s", err, result.Body)
	}

	gatewayCert, gatewayKey := f.issue(t, "spiffe://test.internal/api/gateway/gateway1", time.Now().Add(time.Hour))
	f.register(t, f.leaf, gatewayCert)
	authorize := func(identity *x509.Certificate, body string) int {
		t.Helper()
		r := httptest.NewRequest("POST", "https://internal/internal/v1/access-leases/"+issued.Data.LeaseID+"/authorize", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Request-ID", "test-request")
		r.Header.Set("Idempotency-Key", "exec-authorize")
		r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{identity, f.ca}, VerifiedChains: [][]*x509.Certificate{{identity, f.ca}}}
		recorder := perform(f.h, r)
		if recorder.Code != 200 {
			t.Logf("authorize %d: %s", recorder.Code, recorder.Body)
		}
		return recorder.Code
	}
	digest := cmdplan.ArgvDigest([]string{"ps", "-ef"})
	body := `{"executionId":"execution","claimGeneration":1,"specDigest":"digest","clusterId":"cluster","group":"","resource":"pods","subresource":"exec","namespace":"prod","name":"api","verb":"create","podUid":"pod-uid","container":"app","containerId":"containerd://1","argvDigest":"` + digest + `"}`
	if code := authorize(gatewayCert, body); code != 200 {
		t.Fatalf("valid exec authorize: %d", code)
	}
	if code := authorize(gatewayCert, strings.Replace(body, `"verb":"create"`, `"verb":"get"`, 1)); code != 200 {
		t.Fatalf("valid WebSocket exec authorize: %d", code)
	}
	if code := authorize(f.leaf, body); code != 403 {
		t.Fatalf("worker role authorized exec target: %d", code)
	}
	for name, tampered := range map[string]string{
		"argv":        strings.Replace(body, digest, cmdplan.ArgvDigest([]string{"sh", "-c", "id"}), 1),
		"container":   strings.Replace(body, `"container":"app"`, `"container":"sidecar"`, 1),
		"podUid":      strings.Replace(body, `"podUid":"pod-uid"`, `"podUid":"other"`, 1),
		"containerId": strings.Replace(body, "containerd://1", "containerd://restarted", 1),
		"containerID": strings.Replace(body, `"containerId":"containerd://1"`, `"containerId":""`, 1),
		"verb":        strings.Replace(body, `"verb":"create"`, `"verb":"update"`, 1),
		"subresource": strings.Replace(body, `"subresource":"exec"`, `"subresource":""`, 1),
	} {
		if code := authorize(gatewayCert, tampered); code != 400 && code != 403 {
			t.Fatalf("%s tamper accepted: %d", name, code)
		}
	}
	if err := db.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(ctx, issued.Data.LeaseID, "revocation"); err != nil {
		t.Fatal(err)
	}
	if code := authorize(gatewayCert, body); code != 403 {
		t.Fatalf("revoked exec lease accepted: %d", code)
	}

	// The Gateway exec authorizer binds the same lease to the live Pod and the
	// repeated Validate rechecks revocation, identity, credentials and instance.
	principal := "spiffe://test.internal/api/api/api1"
	server := resolverAPIServer(t, f, principal, f.h)
	defer server.Close()
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{gatewayCert.Raw}, PrivateKey: gatewayKey}}}}
	defer transport.CloseIdleConnections()
	workerCert, _ := f.issue(t, "spiffe://test.internal/gateway/tool-executor/worker", time.Now().Add(time.Hour))
	f.register(t, workerCert)
	authority := gatewayresolver.HTTPAuthority{Client: &http.Client{Transport: transport}, Endpoint: server.URL, Principal: principal}
	execAuthorizer := gatewayresolver.ExecAuthorizer{Authority: authority, Credentials: execCredentials{version: "version"}, Identity: workloadidentity.Authenticator{Roots: f.h.ca, Domain: "test.internal", Audience: "gateway", Active: f.h.active}, Pods: fakePods{uid: "pod-uid", containerID: "containerd://1"}}
	upgrade := httptest.NewRequest("POST", "/gateway/v1/clusters/cluster/api/v1/namespaces/prod/pods/api/exec?command=ps&command=-ef&container=app&stdin=false&tty=false&stdout=true&stderr=true", nil)
	upgrade.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{workerCert}, VerifiedChains: [][]*x509.Certificate{{workerCert, f.ca}}}
	upgrade.Header.Set("X-AegisOps-Lease-ID", issued.Data.LeaseID)
	upgrade.Header.Set("X-AegisOps-Execution-ID", "execution")
	upgrade.Header.Set("X-AegisOps-Claim-Generation", "1")
	upgrade.Header.Set("X-AegisOps-Spec-Digest", "digest")
	upgrade.Header.Set("X-AegisOps-Permit-ID", "permit")
	upgrade.Header.Set("X-AegisOps-Dispatch-ID", "dispatch")
	if _, err := execAuthorizer.AuthorizeExec(upgrade); err == nil {
		t.Fatal("revoked exec lease produced Gateway access")
	}
	if err := db.(store.TargetAccessLeaseStore).CreateTargetAccessLease(ctx, store.ExecutionFence{ExecutionID: "execution", WorkerID: "controlapi:" + holderDigest(workerCert), Generation: 1}, store.TargetAccessLease{LeaseID: "lease2", ExecutionID: "execution", ClusterID: "cluster", ExpiresAt: time.Now().Add(20 * time.Second), Constraints: `{"actorId":"` + actor.ID + `","workerId":"controlapi:` + holderDigest(workerCert) + `","claimGeneration":1,"specDigest":"digest","credentialVersion":"version","group":"","resource":"pods","subresource":"exec","verbs":["create","get"],"namespace":"prod","name":"api","uid":"pod-uid","podUid":"pod-uid","container":"app","containerId":"containerd://1","argvDigest":"` + digest + `"}`}); err != nil {
		t.Fatal(err)
	}
	issue := func(method, lease string, pods fakePods) (k8sgateway.ExecProxyAccess, error) {
		request := httptest.NewRequest(method, "/gateway/v1/clusters/cluster/api/v1/namespaces/prod/pods/api/exec?command=ps&command=-ef&container=app&stdin=false&tty=false&stdout=true&stderr=true", nil)
		request.TLS = upgrade.TLS
		for key, values := range upgrade.Header {
			request.Header[key] = values
		}
		request.Header.Set("X-AegisOps-Lease-ID", lease)
		current := execAuthorizer
		current.Pods = pods
		return current.AuthorizeExec(request)
	}
	access, err := issue(http.MethodPost, "lease2", fakePods{uid: "pod-uid", containerID: "containerd://1"})
	if err != nil {
		t.Fatalf("exec access: %v", err)
	}
	if access.PodUID != "pod-uid" || access.ContainerID != "containerd://1" || access.ArgvDigest != digest || access.Validate == nil {
		t.Fatalf("unbound exec access: %+v", access)
	}
	if _, err := issue(http.MethodGet, "lease2", fakePods{uid: "pod-uid", containerID: "containerd://1"}); err != nil {
		t.Fatalf("WebSocket exec access: %v", err)
	}
	if _, err := issue(http.MethodGet, "lease2", fakePods{uid: "pod-uid", containerID: "containerd://1", deniedVerb: "get"}); err != gatewayresolver.ErrDenied {
		t.Fatalf("WebSocket exec with denied get permission: %v", err)
	}
	if err := access.Validate(ctx); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if _, err := issue(http.MethodPost, "lease2", fakePods{uid: "replaced", containerID: "containerd://1"}); err == nil {
		t.Fatal("replaced Pod UID authorized")
	}
	if err := db.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(ctx, "lease2", "revocation"); err != nil {
		t.Fatal(err)
	}
	if err := access.Validate(ctx); err == nil {
		t.Fatal("revoked lease validated")
	}
}

func holderDigest(cert *x509.Certificate) string {
	u := cert.URIs[0]
	principal := "spiffe://" + u.Host + "/api/tool-executor/worker"
	sum := sha256.Sum256([]byte(principal))
	return hex.EncodeToString(sum[:])
}

type execCredentials struct{ version string }

func (c execCredentials) ExecutionConfig(context.Context, string) ([]byte, string, error) {
	kubeconfig := "apiVersion: v1\nkind: Config\ncurrent-context: c\nclusters:\n- name: c\n  cluster:\n    server: https://127.0.0.1:1\n    insecure-skip-tls-verify: true\nusers:\n- name: u\n  user:\n    token: t\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\n"
	return []byte(kubeconfig), c.version, nil
}
func (c execCredentials) ExecutionVersion(context.Context, string) (string, error) {
	return c.version, nil
}

type fakePods struct {
	uid, containerID string
	deniedVerb       string
	err              error
}

func (p fakePods) CanExec(_ context.Context, _ *rest.Config, verb, _, _ string) (bool, error) {
	return verb != p.deniedVerb, nil
}

func (p fakePods) ContainerInstance(context.Context, *rest.Config, string, string, string) (gatewayresolver.PodContainer, error) {
	return gatewayresolver.PodContainer{UID: p.uid, ContainerID: p.containerID}, p.err
}
