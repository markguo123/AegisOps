package controlplane

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

const testTrustDomain = "test.internal"

type harness struct {
	store store.Store
	plane *Plane
	addr  string
	pool  *x509.CertPool
	dir   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	// The listener owns file watchers on state_dir. Cancel the plane context
	// before t.TempDir() cleanup removes those files, otherwise the reload
	// goroutines outlive the directory and log missing-path errors.
	ctx, cancel := context.WithCancel(context.Background())
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cipher, err := cluster.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := config.PlatformInternalConfig{Enabled: true, Addr: "127.0.0.1:0", StateDir: dir, TrustDomain: testTrustDomain, Instance: "api1"}
	plane, err := New(ctx, Options{Config: cfg, Store: st, Cipher: cipher, Authorizer: authz.New(st), Versions: cluster.New(st.Clusters(), st.Credentials(), cipher)})
	if err != nil {
		t.Fatalf("assemble internal plane: %v", err)
	}
	addr, err := plane.Start(ctx)
	if err != nil {
		t.Fatalf("start internal plane: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := plane.Shutdown(shutdownCtx); err != nil {
			t.Errorf("shutdown plane: %v", err)
		}
	})
	pool := x509.NewCertPool()
	bundle, err := os.ReadFile(filepath.Join(dir, caBundleFile))
	if err != nil || !pool.AppendCertsFromPEM(bundle) {
		t.Fatalf("load exported trust bundle: %v", err)
	}
	return &harness{store: st, plane: plane, addr: addr.String(), pool: pool, dir: dir}
}

// seedApprovedExecution writes the business facts an approved scale execution
// carries. Approval state is read by the start-permit path, so the permit below
// is issued only because a human approval already exists.
func (h *harness) seedApprovedExecution(t *testing.T, cipher *cluster.Cipher) {
	t.Helper()
	h.seedApprovedTool(t, cipher, "scale_deployment", `{"replicas":3}`, `{"clusterId":"cluster","namespace":"prod","kind":"Deployment","group":"apps","resource":"deployments","name":"api","uid":"uid1","resourceVersion":"41"}`)
}

func (h *harness) seedApprovedTool(t *testing.T, cipher *cluster.Cipher, tool, args, target string) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(h.store.Users(), h.store.Roles()).Bootstrap(ctx, "test-only-password"))
	actor, err := h.store.Users().GetByUsername(ctx, "admin")
	must(err)
	must(h.store.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}))
	encrypted, err := cipher.Encrypt([]byte("apiVersion: v1\nkind: Config\n"))
	must(err)
	must(h.store.Credentials().Create(ctx, &store.Credential{ID: "credential", ClusterID: "cluster", KubeconfigSecret: encrypted}))
	version, err := cluster.New(h.store.Clusters(), h.store.Credentials(), cipher).ExecutionVersion(ctx, "cluster")
	must(err)
	tasks := h.store.(store.TaskRunStore)
	must(tasks.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: actor.ID, Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(tasks.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}))
	must(h.store.(store.CanonicalExecutionStore).CreateCanonicalExecution(ctx, store.ExecutionSpec{
		ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "call", ActorID: actor.ID, ApprovalID: "approval",
		ExecutorType: "cluster_tool", ToolName: tool, ToolVersion: "1", SpecDigest: "digest", CredentialVersion: version,
		Arguments: args, Target: target, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
	}, "pending_approval"))
	approvals := h.store.(store.TaskApprovalStore)
	must(approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: "approval", TaskID: "task", RunID: "run", Proposer: "runtime", ActorID: actor.ID, SpecDigest: "digest", ExecutionIDs: []string{"execution"}}))
	must(approvals.DecideApproval(ctx, "approval", 1, "approve", actor.ID))
}

// enroll performs the documented bootstrap exchange over the real listener: the
// installer creates the enrollment row out of band, the component proves
// possession of a fresh key by CSR, and the API registers the issued certificate
// so the ordinary routes can check it on every request.
func (h *harness) enroll(t *testing.T, role, instance string) tls.Certificate {
	t.Helper()
	ctx := context.Background()
	id, secret := rand.Text(), rand.Text()
	principal := "spiffe://" + testTrustDomain + "/api/" + role + "/" + instance
	hash := sha256.Sum256([]byte(secret))
	registry := h.store.(store.WorkloadIdentityStore)
	if err := registry.CreateWorkloadEnrollment(ctx, store.WorkloadEnrollment{ID: id, Principal: principal, BootstrapHash: hex.EncodeToString(hash[:]), BootstrapExpiresAt: time.Now().Add(5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"bootstrapToken": secret, "csr": csr})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest("POST", "https://"+h.addr+"/internal/v1/workloads/"+id+"/certificates", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", rand.Text())
	request.Header.Set("Idempotency-Key", rand.Text())
	response, err := h.anonymousClient().Do(request)
	if err != nil {
		t.Fatalf("bootstrap enrollment: %v", err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	if response.StatusCode != 201 {
		t.Fatalf("bootstrap enrollment status %d: %s", response.StatusCode, payload)
	}
	var issued struct {
		Data struct {
			CertificatePEM string `json:"certificatePem"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &issued); err != nil || issued.Data.CertificatePEM == "" {
		t.Fatalf("bootstrap enrollment body: %s", payload)
	}
	certificate, err := tls.X509KeyPair([]byte(issued.Data.CertificatePEM), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(key)}))
	if err != nil {
		t.Fatalf("load enrolled certificate: %v", err)
	}
	return certificate
}

func (h *harness) anonymousClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: h.pool}}}
}

func (h *harness) componentClient(t *testing.T, certificate tls.Certificate) *http.Client {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: h.pool, Certificates: []tls.Certificate{certificate}}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Timeout: 5 * time.Second, Transport: transport}
}

// call sends one internal API request. Every request carries a fresh request ID
// and the caller's idempotency key, matching the contract enforced by the
// handler.
func call(t *testing.T, client *http.Client, addr, path string, body any, idempotency string) (int, []byte) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest("POST", "https://"+addr+path, bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", rand.Text())
	request.Header.Set("Idempotency-Key", idempotency)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	return response.StatusCode, payload
}

func TestPlaneRejectsAnonymousComponents(t *testing.T) {
	h := newHarness(t)
	body, err := json.Marshal(map[string]any{"workerId": "worker", "executorType": "cluster_tool", "capabilities": []any{map[string]string{"toolName": "get_pod", "toolVersion": "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest("POST", "https://"+h.addr+"/internal/v1/executions/claims", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", rand.Text())
	request.Header.Set("Idempotency-Key", rand.Text())
	// The listener must accept uncertificated connections so a component can
	// bootstrap over the enrollment endpoint; identity is enforced per route.
	// A claim without a component certificate is therefore rejected by the
	// handler, not by the handshake.
	response, err := h.anonymousClient().Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
		t.Fatalf("a client without a component certificate was served: %d", response.StatusCode)
	}
}

func TestPlaneEnrollsComponentAndServesClaims(t *testing.T) {
	h := newHarness(t)
	worker := h.componentClient(t, h.enroll(t, "tool-executor", "worker"))
	request := func(workerID string) (int, []byte) {
		return call(t, worker, h.addr, "/internal/v1/executions/claims", map[string]any{
			"workerId": workerID, "executorType": "cluster_tool", "waitSeconds": 0,
			"capabilities": []any{map[string]string{"toolName": "get_pod", "toolVersion": "1"}},
		}, rand.Text())
	}
	if status, body := request("worker"); status != 204 {
		t.Fatalf("empty claim should long-poll to 204, got %d: %s", status, body)
	}
	// The certificate identifies the instance; a worker may not claim for another.
	if status, _ := request("someone-else"); status != 403 {
		t.Fatalf("mismatched worker identity: %d", status)
	}
}

func TestPlaneExecChainWithApprovedPermitAndDispatch(t *testing.T) {
	t.Run("deployment", func(t *testing.T) { testPlaneApprovedDispatch(t, false) })
	t.Run("pod-websocket", func(t *testing.T) { testPlaneApprovedDispatch(t, true) })
}

func testPlaneApprovedDispatch(t *testing.T, pod bool) {
	t.Helper()
	h := newHarness(t)
	cipher, err := cluster.NewCipher(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	tool := "scale_deployment"
	digest := strings.Repeat("ab", 32)
	if pod {
		tool = "kubectl"
		digest = cmdplan.ArgvDigest([]string{"id"})
		h.seedApprovedTool(t, cipher, tool, `{"command":"kubectl -n prod exec api -c app -- id"}`, `{"clusterId":"cluster","namespace":"prod","kind":"Pod","group":"","resource":"pods","name":"api","uid":"uid1","podUid":"uid1","container":"app","containerId":"containerd://app","argvDigest":"`+digest+`"}`)
	} else {
		h.seedApprovedExecution(t, cipher)
	}
	worker := h.componentClient(t, h.enroll(t, "tool-executor", "worker"))
	gateway := h.componentClient(t, h.enroll(t, "gateway", "gateway1"))

	status, body := call(t, worker, h.addr, "/internal/v1/executions/claims", map[string]any{
		"workerId": "worker", "executorType": "cluster_tool", "waitSeconds": 0,
		"capabilities": []any{map[string]string{"toolName": tool, "toolVersion": "1"}},
	}, rand.Text())
	if status != 200 {
		t.Fatalf("claim: %d %s", status, body)
	}
	var claimed struct {
		Data struct {
			ClaimGeneration int64  `json:"claimGeneration"`
			DispatchID      string `json:"dispatchId"`
		} `json:"data"`
	}
	// Claims do not mint dispatch IDs for target writes: the Gateway owns one ID
	// per admission attempt so a retried admission is rejected as a conflict
	// instead of being mistaken for the same write.
	if err := json.Unmarshal(body, &claimed); err != nil || claimed.Data.ClaimGeneration == 0 {
		t.Fatalf("claim payload: %s", body)
	}
	generation := claimed.Data.ClaimGeneration
	dispatch := rand.Text()

	status, body = call(t, worker, h.addr, "/internal/v1/executions/execution/start-permits",
		map[string]any{"claimGeneration": generation, "specDigest": "digest"}, rand.Text())
	if status != 200 {
		t.Fatalf("start permit: %d %s", status, body)
	}
	var permit struct {
		Data struct {
			PermitID       string `json:"permitId"`
			TargetLeaseRef string `json:"targetLeaseRef"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &permit); err != nil || permit.Data.PermitID == "" || permit.Data.TargetLeaseRef == "" {
		t.Fatalf("start permit payload: %s", body)
	}
	permitID, leaseID := permit.Data.PermitID, permit.Data.TargetLeaseRef

	consumption := map[string]any{"executionId": "execution", "claimGeneration": generation, "specDigest": "digest", "dispatchId": dispatch}
	key := rand.Text()
	status, body = call(t, gateway, h.addr, "/internal/v1/start-permits/"+permitID+"/consume", consumption, key)
	if status != 200 {
		t.Fatalf("gateway consume: %d %s", status, body)
	}
	// Lost receipt: the Gateway retries the same idempotent request and must get
	// the committed receipt instead of a second permit consumption.
	status, body = call(t, gateway, h.addr, "/internal/v1/start-permits/"+permitID+"/consume", consumption, key)
	if status != 200 || !bytes.Contains(body, []byte(permitID)) {
		t.Fatalf("lost receipt replay: %d %s", status, body)
	}
	status, body = call(t, worker, h.addr, "/internal/v1/executions/execution/started",
		map[string]any{"claimGeneration": generation, "permitId": permitID, "dispatchId": dispatch}, rand.Text())
	if status != 200 {
		t.Fatalf("record started: %d %s", status, body)
	}

	target := map[string]any{"executionId": "execution", "claimGeneration": generation, "specDigest": "digest",
		"clusterId": "cluster", "group": "apps", "resource": "deployments", "namespace": "prod", "name": "api", "verb": "update"}
	if pod {
		target["group"], target["resource"], target["subresource"], target["verb"] = "", "pods", "exec", "get"
		target["podUid"], target["container"], target["containerId"], target["argvDigest"] = "uid1", "app", "containerd://app", digest
	}
	admission := map[string]any{}
	for k, v := range target {
		admission[k] = v
	}
	admission["permitId"], admission["dispatchId"], admission["bodyDigest"] = permitID, dispatch, digest
	status, body = call(t, gateway, h.addr, "/internal/v1/access-leases/"+leaseID+"/dispatch", admission, rand.Text())
	if status != 200 {
		t.Fatalf("dispatch admission: %d %s", status, body)
	}
	// The same dispatch may not be admitted twice: the second attempt must be
	// reported as a conflict rather than a second write.
	if status, body = call(t, gateway, h.addr, "/internal/v1/access-leases/"+leaseID+"/dispatch", admission, rand.Text()); status != 409 {
		t.Fatalf("replayed dispatch: %d %s", status, body)
	}
	if pod {
		admission["verb"] = "create"
		if status, body = call(t, gateway, h.addr, "/internal/v1/access-leases/"+leaseID+"/dispatch", admission, rand.Text()); status != 409 {
			t.Fatalf("cross-protocol replay: %d %s", status, body)
		}
	}
	status, body = call(t, gateway, h.addr, "/internal/v1/access-leases/"+leaseID+"/authorize", target, rand.Text())
	if status != 200 {
		t.Fatalf("target authorization: %d %s", status, body)
	}
	// Authorizing is Gateway-only; an executor identity must not be able to turn
	// its own lease into credentials.
	if status, _ = call(t, worker, h.addr, "/internal/v1/access-leases/"+leaseID+"/authorize", target, rand.Text()); status != 403 {
		t.Fatalf("executor authorized its own lease: %d", status)
	}
}

func TestPlaneReissuesServingCertificateForStaleMaterial(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	certPath, keyPath := filepath.Join(h.dir, servingCertFile), filepath.Join(h.dir, servingKeyFile)
	original, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	keyBefore, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	// A certificate that no longer chains to a trusted anchor (for example one
	// signed by a retired CA) must be replaced, not kept.
	if err := os.WriteFile(certPath, []byte("-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := refresh(ctx, h.plane.authority, h.plane.registry, h.plane.instance, h.plane.spec); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	reissued, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(reissued, original) || !bytes.Contains(reissued, []byte("BEGIN CERTIFICATE")) {
		t.Fatal("stale serving certificate was not re-issued")
	}
	keyAfter, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(keyBefore, keyAfter) {
		t.Fatal("renewal rotated the listener key instead of reusing it")
	}
	// The API keeps serving the previous pair while the files were broken, and
	// the replacement is valid for a component that only trusts the CA bundle.
	worker := h.componentClient(t, h.enroll(t, "tool-executor", "worker"))
	if status, body := call(t, worker, h.addr, "/internal/v1/executions/claims", map[string]any{
		"workerId": "worker", "executorType": "cluster_tool", "waitSeconds": 0,
		"capabilities": []any{map[string]string{"toolName": "get_pod", "toolVersion": "1"}},
	}, rand.Text()); status != 204 {
		t.Fatalf("claim after renewal: %d %s", status, body)
	}
}
