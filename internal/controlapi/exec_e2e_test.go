package controlapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"

	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

// execE2EUpstream simulates the target API Server: Pod read, RBAC review and a
// real SPDY exec endpoint. It deliberately never talks to a cluster.
type execE2EUpstream struct {
	server      *httptest.Server
	execs       atomic.Int32
	opened      chan struct{}
	done        chan struct{}
	closed      chan struct{}
	once        sync.Once
	closedOnce  sync.Once
	hold        bool
	podUID      atomic.Value
	containerID atomic.Value
}

func newExecE2EUpstream(t *testing.T, hold bool) *execE2EUpstream {
	t.Helper()
	upstream := &execE2EUpstream{opened: make(chan struct{}), done: make(chan struct{}), closed: make(chan struct{}), hold: hold}
	upstream.podUID.Store("pod-uid")
	upstream.containerID.Store("containerd://1")
	upstream.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods/api":
			w.Header().Set("Content-Type", "application/json")
			pod := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"api","namespace":"prod","uid":"pod-uid"},"spec":{"containers":[{"name":"app","image":"busybox"}]},"status":{"containerStatuses":[{"name":"app","containerID":"containerd://1","state":{"running":{}}}]}}`
			pod = strings.ReplaceAll(pod, "pod-uid", upstream.podUID.Load().(string))
			pod = strings.ReplaceAll(pod, "containerd://1", upstream.containerID.Load().(string))
			_, _ = io.WriteString(w, pod)
		case r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/prod/pods/api/exec":
			upstream.execs.Add(1)
			if strings.Join(r.URL.Query()["command"], " ") != "ps -ef" {
				http.Error(w, "unexpected exec target", http.StatusBadRequest)
				return
			}
			if _, err := httpstream.Handshake(r, w, []string{"v4.channel.k8s.io"}); err != nil {
				return
			}
			type openedStream struct {
				stream httpstream.Stream
				ready  <-chan struct{}
			}
			opened := make(chan openedStream, 3)
			conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, ready <-chan struct{}) error {
				opened <- openedStream{stream: s, ready: ready}
				return nil
			})
			if conn == nil {
				return
			}
			defer conn.Close()
			streams := make(map[string]httpstream.Stream)
			for range 3 {
				select {
				case item := <-opened:
					select {
					case <-item.ready:
						streams[item.stream.Headers().Get("streamType")] = item.stream
					case <-time.After(5 * time.Second):
						return
					}
				case <-time.After(5 * time.Second):
					return
				}
			}
			if streams["stdout"] == nil || streams["stderr"] == nil || streams["error"] == nil {
				return
			}
			_, _ = io.WriteString(streams["stdout"], "diagnostic output")
			_, _ = io.WriteString(streams["stderr"], "Authorization: Bearer secret-value")
			if upstream.hold {
				// Keep the remote command running without a terminal status and
				// observe the transport teardown from the target side. A revoked
				// stream must actually close, not just stop being refreshed.
				upstream.once.Do(func() { close(upstream.opened) })
				go func() {
					_, _ = streams["stdout"].Read(make([]byte, 1))
					upstream.closedOnce.Do(func() { close(upstream.closed) })
				}()
				select {
				case <-upstream.done:
				case <-upstream.closed:
				case <-time.After(15 * time.Second):
				}
				return
			}
			_, _ = io.WriteString(streams["error"], `{"status":"Success"}`)
			for _, stream := range streams {
				_ = stream.Close()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(upstream.done)
		upstream.server.Close()
	})
	return upstream
}

func (u *execE2EUpstream) kubeconfig() string {
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: u.server.Certificate().Raw}))
	return fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: bound\nclusters:\n- name: bound\n  cluster:\n    server: %s\n    certificate-authority-data: %s\nusers:\n- name: bound\n  user:\n    token: target-only-credential\ncontexts:\n- name: bound\n  context:\n    cluster: bound\n    user: bound\n", u.server.URL, ca)
}

type e2eCredentials struct {
	kubeconfig string
	version    string
}

func (c e2eCredentials) ExecutionConfig(context.Context, string) ([]byte, string, error) {
	return []byte(c.kubeconfig), c.version, nil
}

func (c e2eCredentials) ExecutionVersion(context.Context, string) (string, error) {
	return c.version, nil
}

type execE2E struct {
	f          *fixture
	leaseID    string
	permit     store.ExecutionPermit
	claim      store.CanonicalExecutionClaim
	dispatcher executionworker.ClusterDispatcher
	upstream   *execE2EUpstream
}

func execPlan() (store.ExecutionSpec, []string) {
	argv := []string{"ps", "-ef"}
	spec := store.ExecutionSpec{
		ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "call", ApprovalID: "approval",
		ExecutorType: "cluster_tool", ToolName: executionworker.KubectlToolName, ToolVersion: "1",
		SpecDigest: "digest", CredentialVersion: "version",
		Arguments: `{"command":"kubectl -n prod exec api -c app -- ps -ef"}`,
		Target:    execClaimTarget(argv), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
	}
	return spec, argv
}

// newExecE2E wires a real approval, claim, start permit, Worker, Gateway exec
// proxy and a simulated target API Server. approve=false stops after the human
// rejection so the caller can prove no work reaches the Worker or target.
func newExecE2E(t *testing.T, approve bool, lostReceipt *atomic.Bool, hold bool) *execE2E {
	t.Helper()
	return newExecE2EWithFixture(t, newFixture(t), approve, lostReceipt, hold)
}

func newExecE2EWithFixture(t *testing.T, f *fixture, approve bool, lostReceipt *atomic.Bool, hold bool) *execE2E {
	t.Helper()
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
	spec, _ := execPlan()
	spec.ActorID = actor.ID
	if err := f.store.CreateCanonicalExecution(ctx, spec, "pending_approval"); err != nil {
		t.Fatal(err)
	}
	approvals := db.(store.TaskApprovalStore)
	if err := approvals.CreateApproval(ctx, store.ApprovalSpec{ApprovalID: "approval", TaskID: "task", RunID: "run", Proposer: "runtime", ActorID: actor.ID, SpecDigest: "digest", ExecutionIDs: []string{"execution"}}); err != nil {
		t.Fatal(err)
	}
	decision := "reject"
	if approve {
		decision = "approve"
	}
	if err := approvals.DecideApproval(ctx, "approval", 1, decision, actor.ID); err != nil {
		t.Fatal(err)
	}
	env := &execE2E{f: f, claim: store.CanonicalExecutionClaim{ExecutionSpec: spec, Fence: store.ExecutionFence{ExecutionID: "execution", Generation: 1}}}
	if !approve {
		return env
	}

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

	configureExecGateway(t, env, newExecE2EUpstream(t, hold), lostReceipt)
	return env
}

func configureExecGateway(t *testing.T, env *execE2E, upstream *execE2EUpstream, lostReceipt *atomic.Bool) {
	t.Helper()
	f := env.f
	env.upstream = upstream
	gatewayCert, gatewayKey := f.issue(t, "spiffe://test.internal/api/gateway/gateway1", time.Now().Add(time.Hour))
	workerCert, workerKey := f.issue(t, "spiffe://test.internal/gateway/tool-executor/worker", time.Now().Add(time.Hour))
	f.register(t, f.leaf, gatewayCert, workerCert)

	handler := http.Handler(f.h)
	if lostReceipt != nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lostReceipt.Load() && strings.HasSuffix(r.URL.Path, "/dispatch") {
				recorder := httptest.NewRecorder()
				f.h.ServeHTTP(recorder, r)
				if recorder.Code == http.StatusOK {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				for key, values := range recorder.Header() {
					w.Header()[key] = values
				}
				w.WriteHeader(recorder.Code)
				_, _ = w.Write(recorder.Body.Bytes())
				return
			}
			f.h.ServeHTTP(w, r)
		})
	}
	control := resolverAPIServer(t, f, "spiffe://test.internal/api/api/api1", handler)
	t.Cleanup(control.Close)
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{gatewayCert.Raw}, PrivateKey: gatewayKey}}}}
	t.Cleanup(transport.CloseIdleConnections)
	authority := gatewayresolver.HTTPAuthority{Client: &http.Client{Transport: transport}, Endpoint: control.URL, Principal: "spiffe://test.internal/api/api/api1"}
	credentials := e2eCredentials{kubeconfig: upstream.kubeconfig(), version: "version"}
	authorizer := gatewayresolver.ExecAuthorizer{
		Authority:   authority,
		Credentials: credentials,
		Identity:    workloadidentity.Authenticator{Roots: f.h.ca, Domain: "test.internal", Audience: "gateway", Active: f.h.active},
		Pods:        gatewayresolver.ClientPodReader{},
	}
	proxy := k8sgateway.ExecProxy{Authority: authorizer, Streams: k8sgateway.NewStreamRegistry()}
	resources := gatewayresolver.Resolver{Authority: authority, Credentials: credentials, Identity: authorizer.Identity}
	gateway := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exec") || r.Header.Get("Upgrade") != "" {
			proxy.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-AegisOps-Observe-Exec") == "1" {
			rec := httptest.NewRecorder()
			resources.ServeHTTP(rec, r)
			if rec.Code != http.StatusOK {
				t.Logf("observation resolver rejected request: HTTP %d, %s", rec.Code, rec.Body.String())
			}
			for k, values := range rec.Header() {
				for _, v := range values {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		resources.ServeHTTP(w, r)
	}))
	gateway.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	gateway.StartTLS()
	t.Cleanup(gateway.Close)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: workerCert.Raw})
	keyDER, err := x509.MarshalECPrivateKey(workerKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	gatewayCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
	env.dispatcher = executionworker.ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		return &rest.Config{Host: gateway.URL, TLSClientConfig: rest.TLSClientConfig{CAData: gatewayCA, CertData: certPEM, KeyData: keyPEM}}, nil
	}}
}

func (e *execE2E) dispatch(ctx context.Context) (executionworker.Outcome, error) {
	return e.dispatcher.Dispatch(ctx, executionworker.DispatchRequest{Claim: e.claim, Permit: e.permit})
}

func TestKubectlExecEndToEnd(t *testing.T) {
	runKubectlExecEndToEnd(t, newExecE2E)
}

func TestKubectlExecEndToEndMySQL(t *testing.T) {
	if os.Getenv("AEGISOPS_TEST_MYSQL_DSN") == "" {
		t.Skip("AEGISOPS_TEST_MYSQL_DSN is required")
	}
	runKubectlExecEndToEnd(t, func(t *testing.T, approve bool, lost *atomic.Bool, hold bool) *execE2E {
		return newExecE2EWithFixture(t, newFixtureWithStore(t, openControlMySQL(t)), approve, lost, hold)
	})
}

func runKubectlExecEndToEnd(t *testing.T, setup func(*testing.T, bool, *atomic.Bool, bool) *execE2E) {
	t.Run("success", func(t *testing.T) {
		env := setup(t, true, nil, false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		outcome, err := env.dispatch(ctx)
		if err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		if !outcome.Confirmed || outcome.ExitCode == nil || *outcome.ExitCode != 0 || !strings.Contains(outcome.Stdout, "diagnostic output") {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
	})

	t.Run("approval rejected", func(t *testing.T) {
		env := setup(t, false, nil, false)
		result := perform(env.f.h, env.f.request(`{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"kubectl","toolVersion":"1"}],"waitSeconds":0}`, "claim", "/internal/v1/executions/claims"))
		if result.Code != http.StatusNoContent {
			t.Fatalf("rejected approval produced claim work: %d %s", result.Code, result.Body)
		}
		result = perform(env.f.h, env.f.request(`{"claimGeneration":1,"specDigest":"digest"}`, "permit", "/internal/v1/executions/execution/start-permits"))
		if result.Code == http.StatusOK {
			t.Fatalf("rejected approval issued a start permit: %s", result.Body)
		}
	})

	t.Run("lost dispatch receipt", func(t *testing.T) {
		var lost atomic.Bool
		env := setup(t, true, &lost, false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		lost.Store(true)
		if _, err := env.dispatch(ctx); err == nil {
			t.Fatal("lost admission receipt reported success")
		}
		lost.Store(false)
		if _, err := env.dispatch(ctx); err == nil {
			t.Fatal("lost admission receipt was replayed as a new dispatch")
		}
	})

	t.Run("revocation closes active stream", func(t *testing.T) {
		env := setup(t, true, nil, true)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		type dispatchResult struct {
			outcome executionworker.Outcome
			err     error
		}
		finished := make(chan dispatchResult, 1)
		go func() {
			outcome, err := env.dispatch(ctx)
			finished <- dispatchResult{outcome: outcome, err: err}
		}()
		select {
		case <-env.upstream.opened:
		case <-time.After(10 * time.Second):
			t.Fatal("exec stream never reached the simulated target")
		}
		if err := env.f.store.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(context.Background(), env.leaseID, "revocation"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-env.upstream.closed:
		case <-time.After(10 * time.Second):
			t.Fatal("revocation did not close the active target exec stream")
		}
		var result dispatchResult
		select {
		case result = <-finished:
		case <-time.After(10 * time.Second):
			t.Fatal("revocation left the Worker waiting on the closed stream")
		}
		if result.err == nil || result.outcome.Confirmed || result.outcome.ExitCode != nil {
			t.Fatalf("revoked stream must have unknown outcome: %+v", result)
		}
	})
}

func TestRuntimePodExecPreparesWithoutDispatch(t *testing.T) {
	upstream := newExecE2EUpstream(t, false)
	service := executioncontrol.Service{Versions: e2eCredentials{kubeconfig: upstream.kubeconfig(), version: "version"}}
	spec := store.ExecutionSpec{ExecutionID: "exec", SessionID: "session", ActorID: "owner", ToolCallID: "call", ApprovalID: "approval-exec", Target: "cluster", CredentialVersion: "version"}
	command := cmdplan.PodExecRequest{Namespace: "prod", Pod: "api", Argv: []string{"ps", "-ef"}}
	frozen, preview, err := service.PrepareRunPodExec(t.Context(), spec, command)
	if err == nil || frozen != nil || preview != "" {
		t.Fatalf("accepted exec without trusted observation: %+v, %q, %v", frozen, preview, err)
	}
	spec.CredentialVersion = "stale"
	if _, _, err := service.PrepareRunPodExec(t.Context(), spec, command); err == nil {
		t.Fatal("accepted stale credentials")
	}
	if upstream.execs.Load() != 0 {
		t.Fatal("preparing confirmation dispatched exec")
	}
}

func TestRuntimePodExecPersonalApproval(t *testing.T) {
	testRuntimePodExecPersonalApproval(t, newFixture(t))
}

func TestRuntimePodExecPersonalApprovalMySQL(t *testing.T) {
	testRuntimePodExecPersonalApproval(t, newFixtureWithStore(t, openControlMySQL(t)))
}

func testRuntimePodExecPersonalApproval(t *testing.T, f *fixture, scenario ...string) {
	t.Helper()
	db := f.store.(store.Store)
	ctx := t.Context()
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
	must(db.Sessions().Create(ctx, &session.Session{ID: "session", UserID: actor.ID, Mode: session.ModeCluster, Cluster: "cluster",
		Coverage: json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"clusterId":"cluster","namespace":"prod","actions":["read"]}]}`)}))
	must(db.(store.TaskRunStore).CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "session", TurnID: "turn", Status: "pending", Input: `{"mode":"cluster","query":"run ps"}`, Skills: "[]"}))
	upstream := newExecE2EUpstream(t, len(scenario) > 0 && scenario[0] == "active stream revoked")
	authorizer := authz.New(db)
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authorizer}
	f.h.control, err = executioncontrol.NewClusterService(db.(executioncontrol.Store), authorizer, fixedVersions("version"))
	must(err)
	leaf, _ := f.issue(t, "spiffe://test.internal/api/runtime/runtime1", time.Now().Add(time.Hour))
	f.register(t, f.leaf, leaf)
	call := func(path, key, body string) *http.Request {
		req := f.request(body, key, path)
		req.Method = http.MethodPost
		req.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
		return req
	}
	if res := perform(f.h, call("/internal/v1/runs/claims", "claim", `{"workerId":"runtime1","capabilities":["agent.chat.v1"],"leaseSeconds":120,"waitSeconds":0}`)); res.Code != 200 {
		t.Fatalf("claim: %d %s", res.Code, res.Body)
	}
	res := perform(f.h, call("/internal/v1/runs/run/executions", "proposal", `{"claimGeneration":1,"toolCallId":"pod-exec","executionSpec":{"toolName":"kubectl","toolVersion":"2","arguments":{"command":"kubectl exec -n prod api -- ps -ef"}}}`))
	var receipt struct{ Data store.RunExecutionProposal }
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &receipt) != nil || receipt.Data.Status != "approved" || receipt.Data.ApprovalID != "" {
		t.Fatalf("proposal: %d %s", res.Code, res.Body)
	}
	observationID := completeRuntimePodObservation(t, f, upstream, receipt.Data)
	for _, bad := range []string{
		fmt.Sprintf(`{"claimGeneration":1,"toolCallId":"pod-exec","executionSpec":{"toolName":"kubectl","toolVersion":"2","arguments":{"command":"kubectl exec -n prod api -- ps -ef","observationId":"forged"}}}`),
		fmt.Sprintf(`{"claimGeneration":1,"toolCallId":"other","executionSpec":{"toolName":"kubectl","toolVersion":"2","arguments":{"command":"kubectl exec -n prod api -- ps -ef","observationId":%q}}}`, observationID),
		fmt.Sprintf(`{"claimGeneration":1,"toolCallId":"pod-exec","executionSpec":{"toolName":"kubectl","toolVersion":"2","arguments":{"command":"kubectl exec -n prod api -- uname","observationId":%q}}}`, observationID),
		`{"claimGeneration":1,"toolCallId":"pod-exec","executionSpec":{"toolName":"kubectl","toolVersion":"1","arguments":{"command":"kubectl exec -n prod api -- ps -ef"}}}`,
	} {
		if result := perform(f.h, call("/internal/v1/runs/run/executions", "bad-"+store.ExecutionFieldDigest(bad), bad)); result.Code == 200 {
			t.Fatalf("accepted mismatched proof: %s", result.Body)
		}
	}
	f.h.control.Versions = fixedVersions("rotated")
	rotatedBody := fmt.Sprintf(`{"claimGeneration":1,"toolCallId":"pod-exec","executionSpec":{"toolName":"kubectl","toolVersion":"2","arguments":{"command":"kubectl exec -n prod api -- ps -ef","observationId":%q}}}`, observationID)
	if result := perform(f.h, call("/internal/v1/runs/run/executions", "rotated", rotatedBody)); result.Code == 200 {
		t.Fatal("issued card after credential rotation")
	}
	f.h.control.Versions = fixedVersions("version")
	res = perform(f.h, call("/internal/v1/runs/run/executions", "write-proposal", fmt.Sprintf(`{"claimGeneration":1,"toolCallId":"pod-exec","executionSpec":{"toolName":"kubectl","toolVersion":"2","arguments":{"command":"kubectl exec -n prod api -- ps -ef","observationId":%q}}}`, observationID)))
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &receipt) != nil || receipt.Data.Status != "pending_approval" {
		t.Fatalf("write proposal: %d %s", res.Code, res.Body)
	}
	checkpoint := call("/internal/v1/runs/run/checkpoint", "wait", fmt.Sprintf(`{"claimGeneration":1,"expectedCursor":0,"checkpoint":{"approvalId":%q},"waitReason":"approval"}`, receipt.Data.ApprovalID))
	checkpoint.Method = http.MethodPut
	if res := perform(f.h, checkpoint); res.Code != 200 || !strings.Contains(res.Body.String(), `"status":"waiting"`) {
		t.Fatalf("wait for owner confirmation: %d %s", res.Code, res.Body)
	}
	decision := db.(interface {
		DecideRunApproval(context.Context, string, string, string, string, uint64) error
	})
	if decision.DecideRunApproval(ctx, "session", "another-user", receipt.Data.ApprovalID, "yes", 1) == nil {
		t.Fatal("non-owner approved exec")
	}
	if len(scenario) > 0 && scenario[0] == "human rejection" {
		must(decision.DecideRunApproval(ctx, "session", actor.ID, receipt.Data.ApprovalID, "no", 1))
		if result := perform(f.h, f.request(`{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"kubectl","toolVersion":"2"}],"waitSeconds":0}`, "rejected-claim", "/internal/v1/executions/claims")); result.Code != 204 {
			t.Fatalf("rejection left dispatchable work: %d %s", result.Code, result.Body)
		}
		if upstream.execs.Load() != 0 {
			t.Fatal("rejection dispatched exec")
		}
		return
	}
	must(decision.DecideRunApproval(ctx, "session", actor.ID, receipt.Data.ApprovalID, "yes", 1))
	if res := perform(f.h, call("/internal/v1/runs/claims", "resume", `{"workerId":"runtime1","capabilities":["agent.chat.v1"],"waitSeconds":0}`)); res.Code != 200 || !strings.Contains(res.Body.String(), `"claimGeneration":2`) {
		t.Fatalf("resume: %d %s", res.Code, res.Body)
	}
	claim, err := f.h.control.Store.GetExecutionStartState(ctx, receipt.Data.ExecutionID)
	must(err)
	if claim.Status != "approved" || upstream.execs.Load() != 0 {
		t.Fatalf("unexpected post-confirmation state: %s, execs %d", claim.Status, upstream.execs.Load())
	}
	if result := perform(f.h, f.request(`{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"kubectl","toolVersion":"1"}],"waitSeconds":0}`, "old-worker-claim", "/internal/v1/executions/claims")); result.Code != 204 {
		t.Fatalf("old worker claimed new spec: %d %s", result.Code, result.Body)
	}
	if res := perform(f.h, f.request(`{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"kubectl","toolVersion":"2"}],"waitSeconds":0}`, "worker-claim", "/internal/v1/executions/claims")); res.Code != 200 {
		t.Fatalf("worker claim: %d %s", res.Code, res.Body)
	}
	executionID, digest := receipt.Data.ExecutionID, receipt.Data.SpecDigest
	path := "/internal/v1/executions/" + executionID
	res = perform(f.h, f.request(fmt.Sprintf(`{"claimGeneration":1,"specDigest":%q}`, digest), "permit", path+"/start-permits"))
	var issued struct {
		Data struct {
			LeaseID  string `json:"targetLeaseRef"`
			PermitID string `json:"permitId"`
		}
	}
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &issued) != nil || issued.Data.PermitID == "" {
		t.Fatalf("permit: %d %s", res.Code, res.Body)
	}
	permitID := issued.Data.PermitID
	if res := perform(f.h, f.request(fmt.Sprintf(`{"executionId":%q,"claimGeneration":1,"specDigest":%q,"dispatchId":"dispatch"}`, executionID, digest), "consume", "/internal/v1/start-permits/"+permitID+"/consume")); res.Code != 200 {
		t.Fatalf("consume: %d %s", res.Code, res.Body)
	}
	if res := perform(f.h, f.request(fmt.Sprintf(`{"claimGeneration":1,"permitId":%q,"dispatchId":"dispatch"}`, permitID), "started", path+"/started")); res.Code != 200 {
		t.Fatalf("started: %d %s", res.Code, res.Body)
	}
	frozen, err := f.h.control.Store.GetCanonicalExecution(ctx, executionID)
	must(err)
	env := &execE2E{f: f, claim: *frozen, permit: store.ExecutionPermit{ExecutionID: executionID, SpecDigest: digest, ClaimGeneration: 1, PermitID: permitID,
		TargetLeaseRef: issued.Data.LeaseID, DispatchID: "dispatch", ConsumedAt: sql.NullTime{Time: time.Now(), Valid: true}}}
	configureExecGateway(t, env, upstream, nil)
	if len(scenario) > 0 && scenario[0] == "active stream revoked" {
		done := make(chan error, 1)
		go func() {
			outcome, err := env.dispatch(ctx)
			if err == nil && outcome.Confirmed {
				done <- fmt.Errorf("revoked stream was confirmed")
				return
			}
			done <- err
		}()
		select {
		case <-upstream.opened:
		case <-time.After(10 * time.Second):
			t.Fatal("stream did not open")
		}
		must(db.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(ctx, issued.Data.LeaseID, "live-revocation"))
		select {
		case <-upstream.closed:
		case <-time.After(10 * time.Second):
			t.Fatal("revocation did not close target stream")
		}
		select {
		case err := <-done:
			if err == nil || err.Error() == "revoked stream was confirmed" {
				t.Fatalf("invalid revoked outcome: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Worker did not stop")
		}
		if upstream.execs.Load() != 1 {
			t.Fatal("revocation repeated dispatch")
		}
		return
	}
	if len(scenario) > 0 {
		switch scenario[0] {
		case "Pod rebuilt":
			upstream.podUID.Store("replacement-uid")
		case "container restarted":
			upstream.containerID.Store("containerd://replacement")
		case "credential rotated":
			f.h.control.Versions = fixedVersions("rotated")
		case "lease revoked":
			must(db.(store.TargetAccessLeaseStore).RevokeTargetAccessLease(ctx, issued.Data.LeaseID, "test-revocation"))
		}
		outcome, err := env.dispatch(ctx)
		if err == nil || outcome.Confirmed || upstream.execs.Load() != 0 {
			t.Fatalf("changed binding dispatched: %+v %v execs=%d", outcome, err, upstream.execs.Load())
		}
		return
	}
	outcome, err := env.dispatch(ctx)
	if err != nil {
		t.Fatalf("dispatch failed after %d upstream requests: %v", upstream.execs.Load(), err)
	}
	if !outcome.Confirmed || outcome.ExitCode == nil || *outcome.ExitCode != 0 || upstream.execs.Load() != 1 {
		t.Fatalf("unexpected dispatch: %+v, execs %d", outcome, upstream.execs.Load())
	}
	if _, err := env.dispatch(ctx); err == nil || upstream.execs.Load() != 1 {
		t.Fatal("approved execution was dispatched twice")
	}
}

func TestRuntimePodExecAdversarialBindings(t *testing.T) {
	for _, scenario := range []string{"human rejection", "Pod rebuilt", "container restarted", "credential rotated", "lease revoked", "active stream revoked"} {
		t.Run(scenario, func(t *testing.T) { testRuntimePodExecPersonalApproval(t, newFixture(t), scenario) })
	}
}
