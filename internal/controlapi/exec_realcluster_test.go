//go:build realcluster

package controlapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func pemCert(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

func pemKey(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

// clientVersion proves the target API Server answers with the credential under
// test before spending the exec budget on it.
func clientVersion(cfg *rest.Config) (string, error) {
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return "", err
	}
	version, err := client.Discovery().ServerVersion()
	if err != nil {
		return "", err
	}
	return version.GitVersion, nil
}

// shellArgv renders argv into the kubectl command string the platform freezes.
// Every element is single-quoted so the parsed argv is byte-identical, which the
// platform's argv digest check requires.
func shellArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// realCredential feeds the real kubeconfig into the Gateway. The target
// credential is the only identity used for Pod read, RBAC review and SPDY.
type realCredential struct{ kubeconfig []byte }

func (c realCredential) ExecutionConfig(context.Context, string) ([]byte, string, error) {
	return c.kubeconfig, "version", nil
}

func (c realCredential) ExecutionVersion(context.Context, string) (string, error) {
	return "version", nil
}

type realTarget struct {
	namespace string
	pod       string
	container string
	uid       string
	cid       string
}

// pickRealTarget reads live state from the cluster; the test never guesses a
// Pod, UID or container ID, so the Worker's target binding is checked against
// what the API Server actually reports.
func pickRealTarget(t *testing.T, cfg *rest.Config, namespace string) realTarget {
	t.Helper()
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	pods, err := client.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pods in %s: %v", namespace, err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != "Running" || len(pod.Spec.Containers) == 0 {
			continue
		}
		name := pod.Spec.Containers[0].Name
		target := realTarget{namespace: namespace, pod: pod.Name, container: name, uid: string(pod.UID)}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == name && status.ContainerID != "" {
				target.cid = status.ContainerID
			}
		}
		if target.cid != "" {
			return target
		}
	}
	t.Fatalf("no running pod with a container ID in namespace %s", namespace)
	return realTarget{}
}

type realExec struct {
	f        *fixture
	leaseID  string
	permit   store.ExecutionPermit
	claim    store.CanonicalExecutionClaim
	target   realTarget
	dispatch executionworker.ClusterDispatcher
	gateway  *httptest.Server
	apiCert  *x509.Certificate
	apiKey   *ecdsa.PrivateKey
}

// newRealExec wires the real approval, claim, start permit, Worker and Gateway
// against one live API Server. Revocation is delivered over the Gateway's
// internal mTLS revocation endpoint, the same call the platform makes after an
// operator revokes the authorization in the UI.
func newRealExec(t *testing.T, target realTarget, argv []string) *realExec {
	t.Helper()
	kubeconfigPath := os.Getenv("AOPS_REAL_KUBECONFIG")
	if kubeconfigPath == "" {
		kubeconfigPath = "../../local-test/kubeconfig.yaml"
	}
	kubeconfig, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		t.Fatalf("read kubeconfig: %v", err)
	}
	restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		t.Fatalf("parse kubeconfig: %v", err)
	}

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

	command := "kubectl -n " + target.namespace + " exec " + target.pod + " -c " + target.container + " -- " + shellArgv(argv)
	targetJSON := fmt.Sprintf(`{"clusterId":"cluster","namespace":%q,"kind":"Pod","group":"","resource":"pods","name":%q,"uid":%q,"container":%q,"podUid":%q,"containerId":%q,"argvDigest":%q}`,
		target.namespace, target.pod, target.uid, target.container, target.uid, target.cid, cmdplan.ArgvDigest(argv))
	spec := store.ExecutionSpec{
		ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "call", ApprovalID: "approval",
		ExecutorType: "cluster_tool", ToolName: executionworker.KubectlToolName, ToolVersion: "1",
		SpecDigest: "digest", CredentialVersion: "version", ActorID: actor.ID,
		Arguments: `{"command":` + fmt.Sprintf("%q", command) + `}`,
		Target:    targetJSON, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
	}
	if err := f.store.CreateCanonicalExecution(ctx, spec, "pending_approval"); err != nil {
		t.Fatal(err)
	}
	approvals := db.(store.TaskApprovalStore)
	if err := approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: "approval", TaskID: "task", RunID: "run", Proposer: "runtime", ActorID: actor.ID, SpecDigest: "digest", ExecutionIDs: []string{"execution"}}); err != nil {
		t.Fatal(err)
	}
	if err := approvals.DecideApproval(ctx, "approval", 1, "approve", actor.ID); err != nil {
		t.Fatal(err)
	}

	env := &realExec{f: f, target: target, claim: store.CanonicalExecutionClaim{ExecutionSpec: spec, Fence: store.ExecutionFence{ExecutionID: "execution", Generation: 1}}}

	versions := fixedVersions("version")
	resolver := executionworker.ClusterLeaseResolver{Store: db.(store.TargetAccessLeaseStore), Authorizer: allowCluster{}, Credentials: versions}
	f.h.control = &executioncontrol.Service{Store: db.(executioncontrol.Store), Versions: versions, Checker: executionworker.ClusterAuthorizationChecker{Source: executionworker.StoreStartReviewSource{Store: db.(executioncontrol.Store), ResolveTargetLease: resolver.Resolve}, Authorizer: allowCluster{}}}

	if result := perform(f.h, f.request(`{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"kubectl","toolVersion":"1"}],"waitSeconds":0}`, "claim", "/internal/v1/executions/claims")); result.Code != 200 {
		t.Fatalf("claim: %d %s", result.Code, result.Body)
	}
	result := perform(f.h, f.request(`{"claimGeneration":1,"specDigest":"digest"}`, "permit", "/internal/v1/executions/execution/start-permits"))
	if result.Code != 200 {
		t.Fatalf("permit: %d %s", result.Code, result.Body)
	}
	var issued struct {
		Data struct {
			LeaseID  string `json:"targetLeaseRef"`
			PermitID string `json:"permitId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &issued); err != nil || issued.Data.LeaseID == "" || issued.Data.PermitID == "" {
		t.Fatalf("start permit receipt: %v %s", err, result.Body)
	}
	env.leaseID = issued.Data.LeaseID
	if result := perform(f.h, f.request(`{"executionId":"execution","claimGeneration":1,"specDigest":"digest","dispatchId":"dispatch"}`, "consume", "/internal/v1/start-permits/"+issued.Data.PermitID+"/consume")); result.Code != 200 {
		t.Fatalf("consume: %d %s", result.Code, result.Body)
	}
	if result := perform(f.h, f.request(`{"claimGeneration":1,"permitId":"`+issued.Data.PermitID+`","dispatchId":"dispatch"}`, "started", "/internal/v1/executions/execution/started")); result.Code != 200 {
		t.Fatalf("started: %d %s", result.Code, result.Body)
	}
	env.permit = store.ExecutionPermit{ExecutionID: "execution", SpecDigest: "digest", ClaimGeneration: 1, PermitID: issued.Data.PermitID, TargetLeaseRef: env.leaseID, DispatchID: "dispatch", ConsumedAt: sql.NullTime{Time: time.Now(), Valid: true}, ExpiresAt: time.Now().Add(time.Minute)}
	env.claim.Fence.WorkerID = "controlapi:" + holderDigest(f.leaf)

	gatewayCert, gatewayKey := f.issue(t, "spiffe://test.internal/api/gateway/gateway1", time.Now().Add(time.Hour))
	workerCert, workerKey := f.issue(t, "spiffe://test.internal/gateway/tool-executor/worker", time.Now().Add(time.Hour))
	// The Gateway accepts revocation only from an API identity scoped to the
	// Gateway audience: spiffe://<domain>/<audience>/<role>/<instance>.
	apiCert, apiKey := f.issue(t, "spiffe://test.internal/gateway/api/api1", time.Now().Add(time.Hour))
	f.register(t, f.leaf, gatewayCert, workerCert, apiCert)

	control := resolverAPIServer(t, f, "spiffe://test.internal/api/api/api1", http.Handler(f.h))
	t.Cleanup(control.Close)
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{gatewayCert.Raw}, PrivateKey: gatewayKey}}}}
	t.Cleanup(transport.CloseIdleConnections)
	authority := gatewayresolver.HTTPAuthority{Client: &http.Client{Transport: transport}, Endpoint: control.URL, Principal: "spiffe://test.internal/api/api/api1"}
	credentials := realCredential{kubeconfig: kubeconfig}
	authorizer := gatewayresolver.ExecAuthorizer{
		Authority:   authority,
		Credentials: credentials,
		Identity:    workloadidentity.Authenticator{Roots: f.h.ca, Domain: "test.internal", Audience: "gateway", Active: f.h.active},
		Pods:        gatewayresolver.ClientPodReader{},
	}
	streams := k8sgateway.NewStreamRegistry()
	proxy := k8sgateway.ExecProxy{Authority: authorizer, Streams: streams}
	gateway := httptest.NewUnstartedServer(proxy)
	gateway.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	gateway.StartTLS()
	t.Cleanup(gateway.Close)

	revocation := httptest.NewUnstartedServer(k8sgateway.RevocationHandler{
		Identity: workloadidentity.Authenticator{Roots: f.h.ca, Domain: "test.internal", Audience: "gateway", Active: f.h.active},
		Streams:  streams, Instance: "gateway1",
	})
	revocation.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	revocation.StartTLS()
	t.Cleanup(revocation.Close)
	env.gateway = revocation

	certPEM := pemCert(workerCert)
	keyPEM := pemKey(t, workerKey)
	gatewayCA := pemCert(gateway.Certificate())
	env.dispatch = executionworker.ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		return &rest.Config{Host: gateway.URL, TLSClientConfig: rest.TLSClientConfig{CAData: gatewayCA, CertData: certPEM, KeyData: keyPEM}}, nil
	}}

	// Fail fast on unreachable clusters instead of burning the exec budget.
	if _, err := clientVersion(restConfig); err != nil {
		t.Fatalf("cluster unreachable: %v", err)
	}
	env.apiCert, env.apiKey = apiCert, apiKey
	return env
}

// revoke drives the platform revocation path: the API principal calls the
// Gateway's revocation endpoint, then the lease is irreversibly revoked in the
// store, exactly what an operator's UI revocation produces.
func (e *realExec) revoke(t *testing.T) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(e.gateway.Certificate())
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{{Certificate: [][]byte{e.apiCert.Raw}, PrivateKey: e.apiKey}}}}}
	body := bytes.NewBufferString(`{"revocationId":"revocation","executionId":"execution","reason":"operator revoked authorization"}`)
	req, err := http.NewRequest(http.MethodPost, e.gateway.URL+"/internal/v1/access-leases/"+e.leaseID+"/revoke", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "request")
	req.Header.Set("Idempotency-Key", "idempotency")
	response, err := client.Do(req)
	if err != nil {
		t.Fatalf("gateway revocation: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gateway revocation: %d", response.StatusCode)
	}
	if err := e.f.store.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(context.Background(), e.leaseID, "revocation"); err != nil {
		t.Fatal(err)
	}
}

func TestKubectlExecRealClusterAcceptance(t *testing.T) {
	namespace := os.Getenv("AOPS_REAL_NAMESPACE")
	if namespace == "" {
		namespace = "test-complex"
	}
	kubeconfigPath := os.Getenv("AOPS_REAL_KUBECONFIG")
	if kubeconfigPath == "" {
		kubeconfigPath = "../../local-test/kubeconfig.yaml"
	}
	raw, err := os.ReadFile(kubeconfigPath)
	if err != nil {
		t.Fatalf("read kubeconfig: %v", err)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		t.Fatalf("parse kubeconfig: %v", err)
	}
	target := pickRealTarget(t, cfg, namespace)

	t.Run("real cluster exec succeeds", func(t *testing.T) {
		// Candidate commands differ per image; the first one the live container
		// can actually run is the one recorded as evidence.
		candidates := [][]string{
			{"sh", "-c", "echo aegis-real-ok"},
			{"hostname"},
			{"cat", "/etc/hostname"},
		}
		var last string
		for _, argv := range candidates {
			env := newRealExec(t, target, argv)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			outcome, err := env.dispatch.Dispatch(ctx, executionworker.DispatchRequest{Claim: env.claim, Permit: env.permit})
			cancel()
			if err != nil {
				last = err.Error()
				t.Logf("%v failed: %v", argv, err)
				continue
			}
			if !outcome.Confirmed || outcome.ExitCode == nil || *outcome.ExitCode != 0 || strings.TrimSpace(outcome.Stdout) == "" {
				last = fmt.Sprintf("%+v", outcome)
				t.Logf("%v failed: %+v", argv, outcome)
				continue
			}
			t.Logf("argv=%v exit=0 stdout=%q", argv, strings.TrimSpace(outcome.Stdout))
			return
		}
		t.Fatalf("no real exec candidate succeeded: %s", last)
	})

	t.Run("revocation closes a live cluster exec", func(t *testing.T) {
		type result struct {
			outcome executionworker.Outcome
			err     error
			elapsed time.Duration
		}
		var got result
		for _, argv := range [][]string{{"sleep", "20"}, {"sh", "-c", "sleep 20"}} {
			env := newRealExec(t, target, argv)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			started := time.Now()
			finished := make(chan result, 1)
			go func() {
				outcome, err := env.dispatch.Dispatch(ctx, executionworker.DispatchRequest{Claim: env.claim, Permit: env.permit})
				finished <- result{outcome: outcome, err: err, elapsed: time.Since(started)}
			}()
			time.Sleep(3 * time.Second)
			env.revoke(t)
			select {
			case got = <-finished:
			case <-time.After(15 * time.Second):
				cancel()
				t.Fatal("revocation did not end the dispatch; the cluster stream was left running")
			}
			cancel()
			if got.elapsed < 2500*time.Millisecond {
				// The command failed immediately (missing binary), so this run
				// proves nothing about revocation. Try the next candidate.
				t.Logf("%v exited before revocation could prove anything: %+v", argv, got.outcome)
				continue
			}
			if got.elapsed > 12*time.Second {
				t.Fatalf("stream kept running %s after revocation; the 20s command should have been cut short", got.elapsed)
			}
			// The pod must still exist: the platform cut the stream, the target
			// did not go away.
			client, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.CoreV1().Pods(namespace).Get(context.Background(), target.pod, metav1.GetOptions{}); err != nil {
				t.Fatalf("target pod disappeared during revocation: %v", err)
			}
			var code any = "nil"
			if got.outcome.ExitCode != nil {
				code = *got.outcome.ExitCode
			}
			// A 20s remote command cut at ~3s can only have stopped because the
			// platform closed the stream; the Worker outcome is recorded as-is so
			// the accepted "empty EOF looks like success" limitation stays visible.
			t.Logf("revocation cut a live stream after %s: confirmed=%v exitCode=%v goal=%s err=%v", got.elapsed.Round(time.Millisecond), got.outcome.Confirmed, code, got.outcome.Goal, got.err)
			return
		}
		t.Fatalf("revocation was never exercised on a live stream: %+v", got)
	})
}
