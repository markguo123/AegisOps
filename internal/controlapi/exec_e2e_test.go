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
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

// execE2EUpstream simulates the target API Server: Pod read, RBAC review and a
// real SPDY exec endpoint. It deliberately never talks to a cluster.
type execE2EUpstream struct {
	server     *httptest.Server
	execs      atomic.Int32
	opened     chan struct{}
	done       chan struct{}
	closed     chan struct{}
	once       sync.Once
	closedOnce sync.Once
	hold       bool
}

func newExecE2EUpstream(t *testing.T, hold bool) *execE2EUpstream {
	t.Helper()
	upstream := &execE2EUpstream{opened: make(chan struct{}), done: make(chan struct{}), closed: make(chan struct{}), hold: hold}
	upstream.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"api","namespace":"prod","uid":"pod-uid"},"spec":{"containers":[{"name":"app","image":"busybox"}]},"status":{"containerStatuses":[{"name":"app","containerID":"containerd://1","state":{"running":{}}}]}}`)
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

	upstream := newExecE2EUpstream(t, hold)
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
	gateway := httptest.NewUnstartedServer(proxy)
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
	return env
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
