package controlapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestGatewayResolverRealAuthorityAndUpstream(t *testing.T) {
	runGatewayResolver(t, "")
}
func TestGatewayWriteSingleDispatch(t *testing.T) {
	for _, mode := range []string{"normal", "admission_response_lost", "target_response_lost", "two_gateways"} {
		t.Run(mode, func(t *testing.T) { runGatewayResolver(t, mode) })
	}
}
func TestGatewayDeploymentHTTPMySQL(t *testing.T) {
	runGatewayResolverWithFixture(t, "direct_http", newFixtureWithStore(t, openControlMySQL(t)))
}

func runGatewayResolver(t *testing.T, mode string) {
	runGatewayResolverWithFixture(t, mode, newFixture(t))
}

func runGatewayResolverWithFixture(t *testing.T, mode string, f *fixture) {
	ctx := context.Background()
	db := f.store.(store.Store)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	actor, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	must(db.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}))
	var upstreamCalls atomic.Int32
	var writes atomic.Int32
	baseline := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"prod","uid":"uid1","resourceVersion":"41","annotations":{"kept":"value"},"creationTimestamp":null},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"api"}},"template":{"metadata":{"labels":{"app":"api"}},"spec":{"containers":[{"name":"api","image":"stable","securityContext":{"runAsNonRoot":true}}]}},"futureField":"preserved"}}`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.URL.Path != "/apis/apps/v1/namespaces/prod/deployments/api" || r.Header.Get("Authorization") != "Bearer target-only-credential" || r.Header.Get("Impersonate-User") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-AegisOps-Target-Lease") != "" {
			t.Error("upstream request escaped binding or credential isolation")
			w.WriteHeader(403)
			return
		}
		if mode != "" {
			if r.Method == "PUT" {
				writes.Add(1)
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				var object map[string]any
				if json.Unmarshal(raw, &object) != nil {
					t.Error("invalid forwarded body")
					return
				}
				metadata := object["metadata"].(map[string]any)
				annotations := metadata["annotations"].(map[string]any)
				spec := object["spec"].(map[string]any)
				if spec["replicas"] != float64(3) || spec["futureField"] != "preserved" || annotations["kept"] != "value" || annotations["aegisops.io/dispatch-id"] != "dispatch1" {
					t.Error("approved body or dispatch attribution changed")
				}
				if r.Header.Get("Idempotency-Key") != "" {
					t.Error("caller replay hint reached target")
				}
				if mode == "target_response_lost" {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(baseline))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api"}}`))
	}))
	defer upstream.Close()
	cipher, err := cluster.NewCipher(bytes.Repeat([]byte{6}, 32))
	must(err)
	targetCA := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}))
	kubeconfig := fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: bound\nclusters:\n- name: bound\n  cluster:\n    server: %s\n    certificate-authority-data: %s\nusers:\n- name: bound\n  user:\n    token: target-only-credential\ncontexts:\n- name: bound\n  context:\n    cluster: bound\n    user: bound\n", upstream.URL, targetCA)
	encrypted, err := cipher.Encrypt([]byte(kubeconfig))
	must(err)
	credential := &store.Credential{ID: "credential", ClusterID: "cluster", KubeconfigSecret: encrypted}
	must(db.Credentials().Create(ctx, credential))
	clusters := cluster.New(db.Clusters(), db.Credentials(), cipher)
	version, err := clusters.ExecutionVersion(ctx, "cluster")
	must(err)
	tasks := db.(store.TaskRunStore)
	must(tasks.CreateTask(ctx, store.TaskSpec{TaskID: "task", OwnerID: actor.ID, Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	must(tasks.CreateRun(ctx, store.RunSpec{RunID: "run", TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}))
	tool, args, target := "get_deployment", "{}", `{"clusterId":"cluster","namespace":"prod","kind":"Deployment","group":"apps","resource":"deployments","name":"api"}`
	if mode != "" {
		tool = "scale_deployment"
		args = `{"replicas":3}`
		target = `{"clusterId":"cluster","namespace":"prod","kind":"Deployment","group":"apps","resource":"deployments","name":"api","uid":"uid1","resourceVersion":"41"}`
	}
	must(f.store.CreateCanonicalExecution(ctx, store.ExecutionSpec{ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "call", ActorID: actor.ID, ApprovalID: "approval", ExecutorType: "cluster_tool", ToolName: tool, ToolVersion: "1", SpecDigest: "digest", CredentialVersion: version, Arguments: args, Target: target, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}, "pending_approval"))
	approvals := db.(store.TaskApprovalStore)
	must(approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: "approval", TaskID: "task", RunID: "run", Proposer: "runtime", ActorID: actor.ID, SpecDigest: "digest", ExecutionIDs: []string{"execution"}}))
	must(approvals.DecideApproval(ctx, "approval", 1, "approve", actor.ID))
	f.h.control, err = executioncontrol.NewClusterService(db.(executioncontrol.Store), authz.New(db), clusters)
	must(err)
	result := perform(f.h, f.request(strings.ReplaceAll(claimBody, "get_deployment", tool), "claim", "/internal/v1/executions/claims"))
	if result.Code != 200 {
		t.Fatalf("claim: %d", result.Code)
	}
	result = perform(f.h, f.request(`{"claimGeneration":1,"specDigest":"digest"}`, "permit", "/internal/v1/executions/execution/start-permits"))
	if result.Code != 200 {
		t.Fatalf("permit: %d %s", result.Code, result.Body)
	}
	var issued struct {
		Data struct {
			LeaseID  string `json:"targetLeaseRef"`
			PermitID string `json:"permitId"`
		} `json:"data"`
	}
	must(json.Unmarshal(result.Body.Bytes(), &issued))
	gatewayCert, gatewayKey := f.issue(t, "spiffe://test.internal/api/gateway/gateway1", time.Now().Add(time.Hour))
	workerCert, workerKey := f.issue(t, "spiffe://test.internal/gateway/tool-executor/worker", time.Now().Add(time.Hour))
	otherWorker, _ := f.issue(t, "spiffe://test.internal/gateway/tool-executor/other", time.Now().Add(time.Hour))
	registry := db.(store.WorkloadIdentityStore)
	for _, cert := range []*x509.Certificate{f.leaf, gatewayCert, workerCert, otherWorker} {
		id := fingerprint(cert.Raw)
		hash := sha256.Sum256([]byte(id))
		bootstrap := hex.EncodeToString(hash[:])
		must(registry.CreateWorkloadEnrollment(ctx, store.WorkloadEnrollment{ID: id, Principal: cert.URIs[0].String(), BootstrapHash: bootstrap, BootstrapExpiresAt: time.Now().Add(time.Minute)}))
		must(registry.RegisterWorkloadCertificate(ctx, store.WorkloadCertificate{Fingerprint: id, EnrollmentID: id, ExpiresAt: cert.NotAfter}, bootstrap, ""))
	}
	f.h.active = registry.WorkloadCertificateActive
	principal := "spiffe://test.internal/api/api/api1"
	var fault atomic.Int32
	var admissions atomic.Int32
	server := resolverAPIServer(t, f, principal, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dispatch") {
			admissions.Add(1)
			if mode == "admission_response_lost" {
				recorder := httptest.NewRecorder()
				f.h.ServeHTTP(recorder, r)
				if recorder.Code == 200 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				for key, values := range recorder.Header() {
					w.Header()[key] = values
				}
				w.WriteHeader(recorder.Code)
				_, _ = w.Write(recorder.Body.Bytes())
				return
			}
		}
		switch fault.Load() {
		case 1:
			w.WriteHeader(503)
			return
		case 2:
			w.Header().Set("Location", upstream.URL)
			w.WriteHeader(307)
			return
		case 3:
			_, _ = w.Write([]byte(`{"data":null}`))
			return
		}
		f.h.ServeHTTP(w, r)
	}))
	defer server.Close()
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{gatewayCert.Raw}, PrivateKey: gatewayKey}}}}
	defer transport.CloseIdleConnections()
	credentials := &resolverCredentials{Credentials: clusters}
	var identityFault atomic.Bool
	resolver := gatewayresolver.Resolver{Authority: gatewayresolver.HTTPAuthority{Client: &http.Client{Transport: transport}, Endpoint: server.URL, Principal: principal}, Credentials: credentials, Identity: workloadidentity.Authenticator{Roots: f.h.ca, Domain: "test.internal", Audience: "gateway", Active: func(ctx context.Context, fp string) (bool, error) {
		if identityFault.Load() {
			return false, errors.New("private identity backend diagnostic")
		}
		return registry.WorkloadCertificateActive(ctx, fp)
	}}}
	initial := httptest.NewRequest("GET", "/apis/apps/v1/namespaces/prod/deployments/api", nil)
	initial.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{workerCert}, VerifiedChains: [][]*x509.Certificate{{workerCert, f.ca}}}
	binding := gatewayresolver.Binding{LeaseID: issued.Data.LeaseID, ExecutionID: "execution", ClusterID: "cluster", SpecDigest: "digest", Generation: 1}
	if mode != "" {
		binding.PermitID = issued.Data.PermitID
		binding.DispatchID = "dispatch1"
		result = perform(f.h, f.request(`{"executionId":"execution","claimGeneration":1,"specDigest":"digest","dispatchId":"dispatch1"}`, "consume", "/internal/v1/start-permits/"+issued.Data.PermitID+"/consume"))
		if result.Code != 200 {
			t.Fatalf("consume %d %s", result.Code, result.Body)
		}
		result = perform(f.h, f.request(`{"claimGeneration":1,"permitId":"`+issued.Data.PermitID+`","dispatchId":"dispatch1"}`, "started", "/internal/v1/executions/execution/started"))
		if result.Code != 200 {
			t.Fatalf("started %d", result.Code)
		}
	}
	wrong := binding
	wrong.Generation++
	if _, err := resolver.Resolve(ctx, wrong, initial); err == nil {
		t.Fatal("stale generation resolved credentials")
	}
	wrong = binding
	wrong.ClusterID = "other"
	if _, err := resolver.Resolve(ctx, wrong, initial); err == nil {
		t.Fatal("cross-cluster binding accepted")
	}
	unauthenticated := initial.Clone(ctx)
	unauthenticated.TLS = nil
	if _, err := resolver.Resolve(ctx, binding, unauthenticated); err == nil {
		t.Fatal("anonymous worker resolved target")
	}
	wrongAudience := initial.Clone(ctx)
	wrongAudience.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{f.leaf}, VerifiedChains: [][]*x509.Certificate{{f.leaf, f.ca}}}
	if _, err := resolver.Resolve(ctx, binding, wrongAudience); err == nil {
		t.Fatal("API audience accepted by Gateway")
	}
	wrongHolder := initial.Clone(ctx)
	wrongHolder.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{otherWorker}, VerifiedChains: [][]*x509.Certificate{{otherWorker, f.ca}}}
	if _, err := resolver.Resolve(ctx, binding, wrongHolder); err == nil {
		t.Fatal("another active worker used execution lease")
	}
	wrongPeer := resolver
	wrongPeer.Authority.Principal = "spiffe://test.internal/api/api/other"
	if _, err := wrongPeer.Resolve(ctx, binding, initial); err == nil {
		t.Fatal("wrong API workload identity accepted")
	}
	if credentials.reads.Load() != 0 {
		t.Fatal("credentials decrypted before authority accepted binding")
	}
	if mode == "direct_http" {
		gateway := httptest.NewUnstartedServer(resolver)
		gateway.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
		gateway.StartTLS()
		defer gateway.Close()
		gatewayCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
		workerPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: workerCert.Raw})
		key, err := x509.MarshalPKCS8PrivateKey(workerKey)
		must(err)
		config := &rest.Config{Host: gateway.URL + "/gateway/v1/clusters/cluster",
			TLSClientConfig: rest.TLSClientConfig{CAData: gatewayCA, CertData: workerPEM, KeyData: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})},
			ContentConfig:   rest.ContentConfig{ContentType: "application/json"}}
		config.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return resourceTestTransport{next: next, binding: binding}
		})
		clientset, err := kubernetes.NewForConfig(config)
		must(err)
		deployment, err := clientset.AppsV1().Deployments("prod").Get(ctx, "api", metav1.GetOptions{})
		must(err)
		runGatewayScale(t, ctx, mode, resolver, binding, initial, clientset, deployment, &writes, &admissions)
		return
	}
	channel, err := resolver.Open(ctx, binding, initial)
	must(err)
	defer channel.Close()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(channel.CAData) {
		t.Fatal("missing channel trust")
	}
	channelTransport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}
	defer channelTransport.CloseIdleConnections()
	client := &http.Client{Transport: channelTransport, Timeout: 3 * time.Second}
	call := func(method, path string) int {
		r, err := http.NewRequest(method, channel.Endpoint+path, nil)
		must(err)
		r.Header.Set("Authorization", "Bearer "+channel.Token)
		r.Header.Set("Impersonate-User", "forged")
		r.Header.Set("Cookie", "forged=value")
		r.Header.Set("X-AegisOps-Target-Lease", "not-for-upstream")
		response, err := client.Do(r)
		must(err)
		defer response.Body.Close()
		return response.StatusCode
	}
	path := initial.URL.Path
	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: channel.Endpoint, BearerToken: channel.Token, TLSClientConfig: rest.TLSClientConfig{CAData: channel.CAData}, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	must(err)
	deployment, err := clientset.AppsV1().Deployments("prod").Get(ctx, "api", metav1.GetOptions{})
	must(err)
	if deployment.Name != "api" {
		t.Fatal("client-go did not receive bound Deployment")
	}
	if mode != "" {
		replica := resolver
		if mode == "two_gateways" {
			cert, key := f.issue(t, "spiffe://test.internal/api/gateway/gateway2", time.Now().Add(time.Hour))
			id := fingerprint(cert.Raw)
			hash := sha256.Sum256([]byte(id))
			bootstrap := hex.EncodeToString(hash[:])
			must(registry.CreateWorkloadEnrollment(ctx, store.WorkloadEnrollment{ID: id, Principal: cert.URIs[0].String(), BootstrapHash: bootstrap, BootstrapExpiresAt: time.Now().Add(time.Minute)}))
			must(registry.RegisterWorkloadCertificate(ctx, store.WorkloadCertificate{Fingerprint: id, EnrollmentID: id, ExpiresAt: cert.NotAfter}, bootstrap, ""))
			tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}}}
			defer tr.CloseIdleConnections()
			replica.Authority.Client = &http.Client{Transport: tr}
		}
		runGatewayScale(t, ctx, mode, replica, binding, initial, clientset, deployment, &writes, &admissions)
		return
	}
	for _, badPath := range []string{"/apis/apps/v1/namespaces/prod/deployments/other", "/apis/apps/v1/namespaces/other/deployments/api", path + "/status", path + "?watch=true", "/api/v1/namespaces/prod/secrets/key"} {
		if got := call("GET", badPath); got != 403 {
			t.Fatalf("unbound read: %d", got)
		}
	}
	if got := call("PUT", path); got != 403 {
		t.Fatalf("write enabled before dispatch admission: %d", got)
	}
	bodyRequest, err := http.NewRequest("GET", channel.Endpoint+path, strings.NewReader("unexpected-body"))
	must(err)
	bodyRequest.Header.Set("Authorization", "Bearer "+channel.Token)
	bodyResponse, err := client.Do(bodyRequest)
	must(err)
	bodyResponse.Body.Close()
	if bodyResponse.StatusCode != 403 {
		t.Fatal("GET payload forwarded")
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("rejected request reached target: %d", upstreamCalls.Load())
	}
	credential.KubeconfigSecret += "rotated"
	must(db.Credentials().Update(ctx, credential))
	if got := call("GET", path); got != 403 {
		t.Fatalf("rotated credential reused: %d", got)
	}
	credential.KubeconfigSecret = encrypted
	must(db.Credentials().Update(ctx, credential))
	identityFault.Store(true)
	if got := call("GET", path); got != 503 {
		t.Fatalf("identity backend outage misclassified: %d", got)
	}
	identityFault.Store(false)
	for _, failure := range []int32{1, 2, 3} {
		fault.Store(failure)
		if got := call("GET", path); got != 503 {
			t.Fatalf("authority fault %d failed open or misclassified: %d", failure, got)
		}
	}
	fault.Store(0)
	if got := call("GET", path); got != 200 {
		t.Fatalf("authority recovery: %d", got)
	}
	must(db.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(ctx, binding.LeaseID, "revocation"))
	if got := call("GET", path); got != 403 {
		t.Fatalf("revoked lease reused: %d", got)
	}
	server.Close()
	if got := call("GET", path); got != 503 {
		t.Fatalf("authority outage failed open: %d", got)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatal("denied request reached target")
	}
	if credentials.reads.Load() != 1 {
		t.Fatal("unexpected target credential reload")
	}
}

func runGatewayScale(t *testing.T, ctx context.Context, mode string, resolver gatewayresolver.Resolver, binding gatewayresolver.Binding, initial *http.Request, clientset kubernetes.Interface, deployment *appsv1.Deployment, writes, admissions *atomic.Int32) {
	t.Helper()
	update := func(client kubernetes.Interface, object *appsv1.Deployment) int {
		_, err := client.AppsV1().Deployments("prod").Update(ctx, object, metav1.UpdateOptions{})
		if err == nil {
			return 200
		}
		var status interface{ Status() metav1.Status }
		if errors.As(err, &status) {
			return int(status.Status().Code)
		}
		return 0
	}
	three := int32(3)
	candidate := deployment.DeepCopy()
	candidate.Spec.Replicas = &three
	bad := candidate.DeepCopy()
	bad.Spec.Template.Spec.Containers[0].Image = "tampered"
	if got := update(clientset, bad); got != 403 {
		t.Fatalf("image mutation allowed: %d", got)
	}
	bad = candidate.DeepCopy()
	bad.UID = "other"
	if got := update(clientset, bad); got != 403 {
		t.Fatalf("UID mutation allowed: %d", got)
	}
	bad = candidate.DeepCopy()
	bad.ResourceVersion = "42"
	if got := update(clientset, bad); got != 403 {
		t.Fatalf("resourceVersion mutation allowed: %d", got)
	}
	if admissions.Load() != 0 || writes.Load() != 0 {
		t.Fatal("invalid payload consumed admission")
	}
	if mode == "two_gateways" {
		channel, err := resolver.Open(ctx, binding, initial)
		if err != nil {
			t.Fatal(err)
		}
		defer channel.Close()
		second, err := kubernetes.NewForConfig(&rest.Config{Host: channel.Endpoint, BearerToken: channel.Token, TLSClientConfig: rest.TLSClientConfig{CAData: channel.CAData}, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var successes atomic.Int32
		for _, client := range []kubernetes.Interface{clientset, second} {
			wg.Go(func() {
				got := update(client, candidate.DeepCopy())
				if got == 200 {
					successes.Add(1)
				} else if got != 409 {
					t.Errorf("concurrent dispatch status=%d", got)
				}
			})
		}
		wg.Wait()
		if successes.Load() != 1 {
			t.Fatalf("forward winners=%d", successes.Load())
		}
	} else {
		want := 200
		if mode == "admission_response_lost" {
			want = 503
		}
		if mode == "target_response_lost" {
			want = 502
		}
		if got := update(clientset, candidate); got != want {
			t.Fatalf("first update=%d want=%d", got, want)
		}
		if admissions.Load() != 1 {
			t.Fatalf("admission internally retried: %d", admissions.Load())
		}
	}
	if got := update(clientset, candidate); got != 409 {
		t.Fatalf("replayed forwarding permitted: %d", got)
	}
	wantWrites := int32(1)
	if mode == "admission_response_lost" {
		wantWrites = 0
	}
	if writes.Load() != wantWrites {
		t.Fatalf("target dispatches=%d want=%d", writes.Load(), wantWrites)
	}
}

type resolverCredentials struct {
	gatewayresolver.Credentials
	reads atomic.Int32
}

func (c *resolverCredentials) ExecutionConfig(ctx context.Context, id string) ([]byte, string, error) {
	c.reads.Add(1)
	return c.Credentials.ExecutionConfig(ctx, id)
}

func resolverAPIServer(t *testing.T, f *fixture, principal string, handler http.Handler) *httptest.Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uri, _ := url.Parse(principal)
	template := &x509.Certificate{SerialNumber: f.leaf.SerialNumber, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, f.ca, &key.PublicKey, f.caKey)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	return server
}

type resourceTestTransport struct {
	next    http.RoundTripper
	binding gatewayresolver.Binding
}

func (t resourceTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("X-AegisOps-Lease-ID", t.binding.LeaseID)
	req.Header.Set("X-AegisOps-Execution-ID", t.binding.ExecutionID)
	req.Header.Set("X-AegisOps-Spec-Digest", t.binding.SpecDigest)
	req.Header.Set("X-AegisOps-Claim-Generation", "1")
	req.Header.Set("X-AegisOps-Permit-ID", t.binding.PermitID)
	req.Header.Set("X-AegisOps-Dispatch-ID", t.binding.DispatchID)
	req.Header.Set("Impersonate-User", "fixture")
	req.Header.Set("Cookie", "fixture")
	return t.next.RoundTrip(req)
}
