package controlapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/k8s-ai/k8s-ai/internal/agentruntime"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/objectstore"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sessionapi"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
)

func TestGeneralAgentRuntimeMySQL(t *testing.T) {
	testGeneralAgentRuntime(t, openControlMySQL(t))
}

func TestGeneralAgentRuntimeSQLite(t *testing.T) {
	f := newFixture(t)
	testGeneralAgentRuntime(t, f.store.(store.Store))
}

func testGeneralAgentRuntime(t *testing.T, st store.Store) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(st.Users(), st.Roles()).Bootstrap(ctx, "test-only-password"))
	owner, err := st.Users().GetByUsername(ctx, "admin")
	must(err)
	sess := &session.Session{ID: "general-chat", UserID: owner.ID, Mode: session.ModeGeneral}
	must(st.Sessions().Create(ctx, sess))

	modelCalls := 0
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls++
		var body struct {
			Messages []struct{ Role, Content string }
			Tools    []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) < 2 || len(body.Tools) != 0 {
			t.Errorf("unexpected model input: %+v, %v", body, err)
		} else if modelCalls == 1 && body.Messages[len(body.Messages)-1].Content != "hello" {
			t.Errorf("initial query missing: %+v", body.Messages)
		} else if modelCalls == 2 && (len(body.Messages) < 4 || body.Messages[len(body.Messages)-2].Content != "hello from runtime") {
			t.Errorf("durable history missing: %+v", body.Messages)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello from runtime"},"finish_reason":"stop"}]}`))
	}))
	defer model.Close()
	cfg := &config.Config{}
	cfg.LLM.ModelProfiles = []config.ModelProfile{{
		ID: "runtime-model", Model: "test-model", Endpoint: model.URL, ContextWindow: 128000, MaxTokens: 4096,
	}}
	cfg.LLM.DefaultChatModel = "runtime-model"
	chat := service.NewChatWithStoreAndConfig(cfg, st)
	cancelStore := st.(interface {
		CancelRuntimeChatRun(context.Context, string, string) error
	})
	web := sessionapi.New(chat, "runtime-model").WithChatRuntime(cancelStore.CancelRuntimeChatRun).
		AuthenticatedHandler(func(context.Context, string) (*store.User, *store.Role, error) {
			return owner, &store.Role{}, nil
		})
	send := func(key, body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/send-message", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Idempotency-Key", key)
		resp := perform(web, req)
		var data struct{ TurnID string }
		if resp.Code != http.StatusAccepted || json.Unmarshal(resp.Body.Bytes(), &data) != nil || data.TurnID == "" {
			t.Fatalf("web reservation returned %d %s", resp.Code, resp.Body)
		}
		return data.TurnID
	}
	first := send("send", `{"query":"hello"}`)
	if replay := send("send", `{"query":"hello"}`); replay != first {
		t.Fatalf("web idempotency returned turn %s, expected %s", replay, first)
	}

	f := newFixtureWithStore(t, st)
	f.h.runtime = &executioncontrol.RuntimeService{Store: st.(executioncontrol.RuntimeStore), Authorizer: authz.New(st)}
	leaf, key := f.issue(t, "spiffe://test.internal/api/runtime/runtime1", time.Now().Add(time.Hour))
	server := httptest.NewUnstartedServer(f.h)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{
		{Certificate: [][]byte{leaf.Raw, f.ca.Raw}, PrivateKey: key},
	}
	api, err := controlclient.New(server.URL, client)
	must(err)
	engine := &agentruntime.GeneralEngine{Config: cfg, Checkpoints: RuntimeClient{Origin: server.URL, HTTP: client}}
	runner, err := agentruntime.New(api, "runtime1", engine)
	must(err)
	worked, err := runner.Poll(ctx)
	must(err)
	if !worked || modelCalls != 1 {
		t.Fatalf("runtime did not process one run: worked=%v calls=%d", worked, modelCalls)
	}
	runs := st.(store.RuntimeAPIStore)
	run, err := runs.GetRunSnapshot(ctx, "run-"+first)
	must(err)
	if run.Status != "succeeded" {
		t.Fatalf("runtime run: %+v", run)
	}
	events, err := st.(store.ChatStore).ChatEventsAfter(ctx, sess.ID, 0, 10)
	must(err)
	raw, err := json.Marshal(events)
	must(err)
	if !bytes.Contains(raw, []byte("hello from runtime")) || !bytes.Contains(raw, []byte(`"status":"done"`)) {
		t.Fatalf("durable answer or terminal event missing: %s", raw)
	}
	send("follow-up", `{"query":"continue"}`)
	worked, err = runner.Poll(ctx)
	must(err)
	if !worked || modelCalls != 2 {
		t.Fatalf("runtime did not process follow-up: worked=%v calls=%d", worked, modelCalls)
	}
	pending := send("cancel-me", `{"query":"cancel this turn"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sess.ID+"/cancel", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	res := perform(web, req)
	if res.Code != http.StatusOK {
		t.Fatalf("cancel returned %d %s", res.Code, res.Body)
	}
	run, err = runs.GetRunSnapshot(ctx, "run-"+pending)
	must(err)
	if run.Status != "canceled" {
		t.Fatalf("pending run not canceled: %+v", run)
	}
}

func openControlMySQL(t *testing.T) store.Store {
	t.Helper()
	dsn := os.Getenv("AEGISOPS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("AEGISOPS_TEST_MYSQL_DSN is required")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	cfg.DBName = "aegisops_stream_" + rand.Text()
	if _, err := admin.Exec("CREATE DATABASE " + cfg.DBName + " CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + cfg.DBName) })
	st, err := store.OpenMySQL(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRuntimeReadProposalMySQL(t *testing.T) {
	testRuntimeReadProposal(t, openControlMySQL(t), false)
}

func TestRuntimePodReadProposalMySQL(t *testing.T) {
	testRuntimeReadProposal(t, openControlMySQL(t), true)
}

func TestRuntimePodReadProposalSQLite(t *testing.T) {
	f := newFixture(t)
	testRuntimeReadProposal(t, f.store.(store.Store), true)
}

func TestRuntime04ESQLite(t *testing.T) {
	f := newFixture(t)
	testRuntimeReadProposal(t, f.store.(store.Store), true, true, true)
}

func TestRuntimeResourceReadSQLite(t *testing.T) {
	f := newFixture(t)
	testRuntimeReadProposal(t, f.store.(store.Store), true, true)
}

func testRuntimeReadProposal(t *testing.T, db store.Store, podOnly bool, structured ...bool) {
	ctx := t.Context()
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
		ID: "session", UserID: user.ID, Mode: session.ModeCluster, Cluster: "cluster",
		Coverage: json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"prod","Actions":["read"]}]}`),
	}))
	runs := db.(store.TaskRunStore)
	must(db.Turns().Create(ctx, &session.Turn{ID: "turn", SessionID: "session", UserID: user.ID, Status: session.TurnRunning}))
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "session", TurnID: "turn", Status: "pending", Input: "{}", Skills: "[]"}))
	if len(structured) > 0 {
		sess, err := db.Sessions().Get(ctx, "session")
		must(err)
		sess.Coverage = json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"*","Actions":["read"]},{"ClusterID":"cluster","Namespace":"*","Actions":["logs"]},{"ClusterID":"cluster","ClusterScoped":true,"Actions":["read"]}]}`)
		must(db.Sessions().Update(ctx, sess))
	}
	f := newFixtureWithStore(t, db)
	authzSvc := authz.New(db)
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authzSvc}
	var upstreamCalls atomic.Int32
	var writes, podReads, podLists, eventLists, allPodLists atomic.Int32
	var missingScanService atomic.Bool
	mutationFixture := newOperationFixture()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(structured) > 1 && mutationFixture.serve(w, r) {
			return
		}
		if missingScanService.Load() && strings.HasSuffix(r.URL.Path, "/services") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"ServiceUnavailable","message":"service evidence unavailable","code":503}`)
			return
		}
		if len(structured) > 0 && serveScanReadFixture(w, r) {
			return
		}
		if len(structured) > 0 && serveStructuredReadFixture(w, r) {
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods/api-pod" &&
			r.Header.Get("Authorization") == "Bearer target-credential" {
			podReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"api-pod","namespace":"prod","uid":"pod-uid","resourceVersion":"12"},"spec":{"containers":[{"name":"app","image":"stable","env":[{"name":"APP_SECRET","value":"fixture-raw-env-value"}]}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"False","reason":"ContainersNotReady"}],"containerStatuses":[{"name":"app","image":"stable","restartCount":4,"ready":false,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods" &&
			r.URL.RawQuery == "limit=100" && r.Header.Get("Authorization") == "Bearer target-credential" {
			podLists.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","metadata":{"continue":"next"},"items":[{"metadata":{"namespace":"prod","name":"api-pod"}},{"metadata":{"namespace":"prod","name":"different-pod"}},{"metadata":{"namespace":"other","name":"api-other"}}]}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/events" &&
			(r.URL.RawQuery == "fieldSelector=involvedObject.uid%3Dpod-uid&limit=100" || r.URL.RawQuery == "limit=100" || r.URL.RawQuery == "fieldSelector=involvedObject.uid%3Dold-uid&limit=100") &&
			r.Header.Get("Authorization") == "Bearer target-credential" {
			eventLists.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"EventList","metadata":{"continue":"next"},"items":[{"metadata":{"namespace":"prod","name":"observed"},"involvedObject":{"kind":"Pod","namespace":"prod","name":"api-pod","uid":"pod-uid"},"reason":"BackOff"},{"metadata":{"namespace":"prod","name":"replaced"},"involvedObject":{"kind":"Pod","namespace":"prod","name":"api-pod","uid":"old-uid"},"reason":"OLD_POD_EVENT"}]}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods" &&
			r.URL.RawQuery == "limit=100" && r.Header.Get("Authorization") == "Bearer target-credential" {
			allPodLists.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"namespace":"prod","name":"api"}},{"metadata":{"namespace":"other","name":"api"}},{"metadata":{"namespace":"prod","name":"api-prefix"}}]}`)
			return
		}
		upstreamCalls.Add(1)
		if (r.Method != http.MethodGet && r.Method != http.MethodPut) || r.URL.Path != "/apis/apps/v1/namespaces/prod/deployments/api" ||
			r.Header.Get("Authorization") != "Bearer target-credential" {
			t.Errorf("unexpected Gateway upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPut {
			var update struct{ Spec struct{ Replicas int } }
			if json.NewDecoder(r.Body).Decode(&update) != nil || update.Spec.Replicas != 3 || writes.Add(1) != 1 {
				t.Error("invalid or duplicate write")
			}
		}
		replicas := 1
		if writes.Load() > 0 {
			replicas = 3
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"prod","uid":"observed-uid","resourceVersion":"42","creationTimestamp":null},"spec":{"replicas":%d,"selector":{"matchLabels":{"app":"api"}},"template":{"metadata":{"labels":{"app":"api"}},"spec":{"containers":[{"name":"api","image":"stable"}]}}}}`, replicas)
	}))
	defer upstream.Close()
	targetCA := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}))
	credentials := e2eCredentials{version: "version", kubeconfig: fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: bound\nclusters:\n- name: bound\n  cluster:\n    server: %s\n    certificate-authority-data: %s\nusers:\n- name: bound\n  user:\n    token: target-credential\ncontexts:\n- name: bound\n  context:\n    cluster: bound\n    user: bound\n", upstream.URL, targetCA)}
	f.h.control, err = executioncontrol.NewClusterService(db.(executioncontrol.Store), authzSvc, credentials)
	must(err)
	if len(structured) > 1 {
		f.h.control.SecretAccess = "read_on_demand"
		f.h.control.CreateConfig = config.CreateConfig{Enabled: true, MaxObjectsPerCall: 5, MaxManifestBytes: 65536}
		sess, err := db.Sessions().Get(ctx, "session")
		must(err)
		sess.Namespace = "prod"
		sess.Coverage = json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"prod","Actions":["read"]}]}`)
		must(db.Sessions().Update(ctx, sess))
	}
	const principal = "spiffe://test.internal/api/runtime/runtime1"
	leaf, key := f.issue(t, principal, time.Now().Add(time.Hour))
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
	// Replay the model's logical call, including its stable subcall identities.
	// Independent call IDs intentionally create independent executions.
	const body = `{"claimGeneration":1,"toolCallId":"request.scale-observe.0","executionSpec":{"toolName":"get_deployment","toolVersion":"1","arguments":{"namespace":"prod","name":"api"}}}`
	first, replay := send("first", body), send("retry", body)
	if first.Code != 200 || replay.Code != 200 || first.Body.String() != replay.Body.String() {
		t.Fatalf("proposal or tool call replay returned %d %s / %d %s", first.Code, first.Body, replay.Code, replay.Body)
	}
	if conflict := send("first", strings.Replace(body, `"request.scale-observe.0"`, `"different-call"`, 1)); conflict.Code != 409 {
		t.Fatalf("idempotency key reuse returned %d: %s", conflict.Code, conflict.Body)
	}
	for _, tc := range []struct {
		query string
		code  int
	}{
		{strings.Replace(body, "prod", "other", 1), 403},
		{strings.Replace(body, "get_deployment", "scale_deployment", 1), 400},
		{strings.Replace(body, `"api"`, `"different"`, 1), 409},
		{strings.Replace(body, `"claimGeneration":1`, `"claimGeneration":2`, 1), 409},
	} {
		res := send(rand.Text(), tc.query)
		if len(structured) > 0 && len(structured) < 2 && tc.code == 403 {
			tc.code = 409
		}
		if res.Code != tc.code {
			t.Errorf("proposal returned %d, want %d: %s", res.Code, tc.code, res.Body)
		}
	}
	var result struct{ Data store.RunExecutionProposal }
	must(json.Unmarshal(first.Body.Bytes(), &result))
	execution, err := db.(executioncontrol.Store).GetCanonicalExecution(ctx, result.Data.ExecutionID)
	must(err)
	if execution.ApprovalKind != "auto_read" || execution.ActorID != user.ID || execution.RunID != "run" ||
		execution.SpecDigest != result.Data.SpecDigest || !strings.Contains(execution.Target, `"namespace":"prod"`) {
		t.Fatalf("incorrect frozen execution: %+v", execution)
	}
	const apiPrincipal = "spiffe://test.internal/api/api/api1"
	server := resolverAPIServer(t, f, apiPrincipal, f.h)
	defer server.Close()
	client := server.Client()
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{
		{Certificate: [][]byte{leaf.Raw, f.ca.Raw}, PrivateKey: key},
	}
	api, err := controlclient.New(server.URL, client)
	must(err)
	proposal, err := api.ProposeDeploymentRead(ctx, "via-client", "run", 1, "request.scale-observe.0", "prod", "api")
	must(err)
	if proposal.ExecutionID != result.Data.ExecutionID {
		t.Fatalf("client replay changed execution: %+v", proposal)
	}
	gatewayLeaf, gatewayKey := f.issue(t, "spiffe://test.internal/api/gateway/gateway1", time.Now().Add(time.Hour))
	gatewayTransport := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: f.h.ca,
		Certificates: []tls.Certificate{{Certificate: [][]byte{gatewayLeaf.Raw}, PrivateKey: gatewayKey}},
	}}
	defer gatewayTransport.CloseIdleConnections()
	fixtureCipher, _ := cluster.NewCipher([]byte("01234567890123456789012345678901"))
	resolver := gatewayresolver.Resolver{Cipher: fixtureCipher,
		Authority:   gatewayresolver.HTTPAuthority{Client: &http.Client{Transport: gatewayTransport}, Endpoint: server.URL, Principal: apiPrincipal},
		Credentials: credentials, Identity: workloadidentity.Authenticator{
			Roots: f.h.ca, Domain: "test.internal", Audience: "gateway",
			Active: func(context.Context, string) (bool, error) { return true, nil },
		},
	}
	gateway := httptest.NewUnstartedServer(resolver)
	gateway.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	gateway.StartTLS()
	defer gateway.Close()
	workerLeaf, workerKey := f.issue(t, "spiffe://test.internal/gateway/tool-executor/worker", time.Now().Add(time.Hour))
	keyBytes, err := x509.MarshalPKCS8PrivateKey(workerKey)
	must(err)
	workerAPIClient := *client
	workerTransport := client.Transport.(*http.Transport).Clone()
	defer workerTransport.CloseIdleConnections()
	workerTransport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{f.leaf.Raw}, PrivateKey: f.clientKey}}
	workerAPIClient.Transport = workerTransport
	workerAPI, err := controlclient.New(server.URL, &workerAPIClient)
	must(err)
	dispatcher := executionworker.ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		return &rest.Config{Host: gateway.URL, TLSClientConfig: rest.TLSClientConfig{
			CAData:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw}),
			CertData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: workerLeaf.Raw}),
			KeyData:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}),
		}}, nil
	}}
	if len(structured) > 1 {
		dispatcher.KubectlBin, _ = exec.LookPath("kubectl")
		if dispatcher.KubectlBin == "" && runtime.GOOS == "windows" {
			if _, err := os.Stat(`C:\kube\kubectl.exe`); err == nil {
				dispatcher.KubectlBin = `C:\kube\kubectl.exe`
			}
		}
	}
	worker, err := executionworker.NewRemote(workerAPI, []controlclient.Capability{{ToolName: "operation_prepare", ToolVersion: "1"}, {ToolName: "kubectl", ToolVersion: "4"}, {ToolName: "create_validate", ToolVersion: "1"}, {ToolName: "create_resource", ToolVersion: "1"}, {ToolName: "get_secret_info", ToolVersion: "1"}, {ToolName: "get_secret_value", ToolVersion: "1"}, {ToolName: "get_deployment", ToolVersion: "1"}, {ToolName: "scale_deployment", ToolVersion: "1"}, {ToolName: "get_pod", ToolVersion: "1"}, {ToolName: "get_pods", ToolVersion: "1"}, {ToolName: "get_events", ToolVersion: "1"}, {ToolName: "get_resource", ToolVersion: "1"}, {ToolName: "list_resources", ToolVersion: "1"}, {ToolName: "get_logs", ToolVersion: "1"}, {ToolName: executionworker.PodLogObserveTool, ToolVersion: "1"}, {ToolName: "scan_cluster", ToolVersion: "1"}, {ToolName: "diagnose_resource", ToolVersion: "1"}, {ToolName: "node_metrics", ToolVersion: "1"}},
		dispatcher, executionworker.Config{ExecutorType: "cluster_tool", WorkerID: "worker"})
	must(err)
	workerCtx, stop := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() { workerDone <- worker.Run(workerCtx) }()
	defer func() { stop(); must(<-workerDone) }()
	var view controlclient.RunExecutionView
	for view.Result == nil && workerCtx.Err() == nil {
		view, err = api.ReadRunExecution(workerCtx, rand.Text(), "run", 1, proposal)
		if workerCtx.Err() == nil {
			must(err)
		}
		if view.Result == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if view.Status != "succeeded" || view.Result == nil ||
		!bytes.Contains(view.Result.Summary, []byte(`"uid":"observed-uid"`)) || upstreamCalls.Load() != 1 {
		t.Fatalf("runtime result missing Gateway observation: %+v, upstream calls=%d", view, upstreamCalls.Load())
	}
	if _, err := api.ReadRunExecution(ctx, "stale-result", "run", 2, proposal); err == nil {
		t.Fatal("stale generation read the execution")
	}
	if len(structured) > 1 {
		test04EChain(t, db, f, api, dispatcher.KubectlBin, fixtureCipher, mutationFixture, gateway, client)
		return
	}
	if len(structured) > 0 {
		replicaControl, err := executioncontrol.NewClusterService(db.(executioncontrol.Store), authzSvc, credentials)
		must(err)
		replica, err := New(f.h.ledger, Config{ClientCAs: f.h.ca, TrustDomain: f.h.domain, CertificateActive: f.h.active, Runtime: &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authzSvc}, ExecutionControl: replicaControl})
		must(err)
		sendReplica := func(key, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/runs/run/executions", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Request-ID", "replica")
			req.Header.Set("Idempotency-Key", key)
			req.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
			candidate := replica
			if strings.HasPrefix(key, "forged-cursor-") {
				candidate, err = New(f.h.ledger, Config{ClientCAs: f.h.ca, TrustDomain: f.h.domain, CertificateActive: f.h.active, Runtime: &executioncontrol.RuntimeService{Store: forgedCursorRuntimeStore{db.(executioncontrol.RuntimeStore)}, Authorizer: authzSvc}, ExecutionControl: replicaControl})
				must(err)
			}
			response := perform(candidate, req)
			// This fixture has no outbox broadcaster. Deliver its wake-up to the
			// polling replica explicitly; continuation validation stays in replica.
			if response.Code == 200 {
				f.h.Notify("cluster_tool")
			}
			return response
		}
		testStructuredReadChain(t, api, send, sendReplica)
		testScanReadChain(t, api)
		missingScanService.Store(true)
		testNamespaceScanRead(t, db, api)
		return
	}
	if podOnly {
		pod, err := api.ProposePodRead(ctx, "pod-read", "run", 1, "pod-observe", "prod", "api-pod")
		must(err)
		var podView controlclient.RunExecutionView
		for podView.Result == nil && workerCtx.Err() == nil {
			next, err := api.ReadRunExecution(workerCtx, rand.Text(), "run", 1, pod)
			if workerCtx.Err() != nil {
				break
			}
			must(err)
			podView = next
			if podView.Result == nil {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if podView.Status != "succeeded" || podView.Result == nil ||
			!bytes.Contains(podView.Result.Summary, []byte(`"phase":"Running"`)) ||
			!bytes.Contains(podView.Result.Summary, []byte(`"restartCount":4`)) ||
			!bytes.Contains(podView.Result.Summary, []byte(`"state":"waiting:CrashLoopBackOff"`)) ||
			bytes.Contains(podView.Result.Summary, []byte("fixture-raw-env-value")) || podReads.Load() != 1 {
			t.Fatalf("Pod observation did not reach the runtime: %+v, upstream reads=%d", podView, podReads.Load())
		}
		if _, err := api.ProposePodRead(ctx, "pod-out-of-scope", "run", 1, "pod-other", "other", "api-pod"); err == nil {
			t.Fatal("Pod query escaped the session coverage")
		}
		candidate, err := api.ProposePodCandidates(ctx, "pod-candidates", "run", 1, "pod-candidates", "prod", "api")
		must(err)
		var candidateView controlclient.RunExecutionView
		for candidateView.Result == nil && workerCtx.Err() == nil {
			next, err := api.ReadRunExecution(workerCtx, rand.Text(), "run", 1, candidate)
			if workerCtx.Err() != nil {
				break
			}
			must(err)
			candidateView = next
			if candidateView.Result == nil {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if candidateView.Status != "succeeded" || candidateView.Result == nil || podLists.Load() != 1 {
			t.Fatalf("candidate lookup returned %s, Kubernetes lists: %d", candidateView.Status, podLists.Load())
		}
		raw := string(candidateView.Result.Summary)
		if !strings.Contains(raw, `"name":"api-pod"`) || !strings.Contains(raw, `"incomplete":true`) ||
			strings.Contains(raw, "different-pod") || strings.Contains(raw, "api-other") {
			t.Fatalf("unexpected filtered candidate receipt: %s", raw)
		}
		if _, err := api.ProposePodCandidates(ctx, "candidate-out-of-scope", "run", 1, "candidate-other", "other", "api"); err == nil {
			t.Fatal("candidate list escaped the session coverage")
		}
		if _, err := api.ProposePodEvents(ctx, "event-other-pod", "run", 1, "events-other", "prod", "other-pod", pod.ExecutionID); err == nil {
			t.Fatal("Pod observation was reused for events of a different name")
		}
		if _, err := api.ProposePodEvents(ctx, "event-wrong-observation", "run", 1, "events-wrong", "prod", "api-pod", candidate.ExecutionID); err == nil {
			t.Fatal("Pod candidate list was accepted as an identity observation")
		}
		events, err := api.ProposePodEvents(ctx, "pod-events", "run", 1, "pod-events", "prod", "api-pod", pod.ExecutionID)
		must(err)
		var eventsView controlclient.RunExecutionView
		for eventsView.Result == nil && workerCtx.Err() == nil {
			next, err := api.ReadRunExecution(workerCtx, rand.Text(), "run", 1, events)
			if workerCtx.Err() != nil {
				break
			}
			must(err)
			eventsView = next
			if eventsView.Result == nil {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if eventsView.Status != "succeeded" || eventsView.Result == nil || eventLists.Load() != 1 {
			t.Fatalf("event lookup returned %s, Kubernetes lists: %d", eventsView.Status, eventLists.Load())
		}
		eventSummary := string(eventsView.Result.Summary)
		if !strings.Contains(eventSummary, `"reason":"BackOff"`) || !strings.Contains(eventSummary, `"incomplete":true`) ||
			strings.Contains(eventSummary, "OLD_POD_EVENT") {
			t.Fatalf("unexpected event receipt: %s", eventSummary)
		}
		namespaceEvents, err := api.ProposeFilteredNamespaceEvents(ctx, "namespace-events", "run", 1, "namespace-events", "prod", model.KubernetesEventQuery{UID: "old-uid", Kind: "Pod", Name: "api-pod"})
		must(err)
		var namespaceView controlclient.RunExecutionView
		for namespaceView.Result == nil && workerCtx.Err() == nil {
			next, err := api.ReadRunExecution(workerCtx, rand.Text(), "run", 1, namespaceEvents)
			if workerCtx.Err() != nil {
				break
			}
			must(err)
			namespaceView = next
			if namespaceView.Result == nil {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if namespaceView.Status != "succeeded" || namespaceView.Result == nil || eventLists.Load() != 2 ||
			!strings.Contains(string(namespaceView.Result.Summary), "OLD_POD_EVENT") || strings.Contains(string(namespaceView.Result.Summary), "BackOff") {
			t.Fatalf("namespace events not confirmed: %s, Kubernetes lists: %d", namespaceView.Status, eventLists.Load())
		}
		if _, err := api.ProposePodCandidates(ctx, "candidate-no-wildcard", "run", 1, "candidate-global-denied", "*", "api"); err == nil {
			t.Fatal("finite namespace coverage allowed a cluster-wide list")
		}
		allSession, err := db.Sessions().Get(ctx, "session")
		must(err)
		allSession.ID = "all-session"
		allSession.Coverage = json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"*","Actions":["read"]}]}`)
		must(db.Sessions().Create(ctx, allSession))
		must(runs.CreateRun(ctx, store.RunSpec{RunID: "all-run", SessionID: allSession.ID, TurnID: "all-turn",
			Status: "pending", Input: "{}", Skills: "[]"}))
		allClaim, err := api.ClaimRun(ctx, "claim-all", "runtime1", 0)
		must(err)
		if allClaim == nil || allClaim.RunID != "all-run" {
			t.Fatalf("missing wildcard-covered run: %+v", allClaim)
		}
		allProposal, err := api.ProposePodCandidates(ctx, "candidate-global", allClaim.RunID, allClaim.ClaimGeneration, "candidate-global", "*", "api")
		must(err)
		var allView controlclient.RunExecutionView
		for allView.Result == nil && workerCtx.Err() == nil {
			next, err := api.ReadRunExecution(workerCtx, rand.Text(), allClaim.RunID, allClaim.ClaimGeneration, allProposal)
			if workerCtx.Err() != nil {
				break
			}
			must(err)
			allView = next
			if allView.Result == nil {
				time.Sleep(100 * time.Millisecond)
			}
		}
		if allView.Status != "succeeded" || allView.Result == nil || allPodLists.Load() != 1 {
			t.Fatalf("wildcard lookup returned %s, Kubernetes lists: %d", allView.Status, allPodLists.Load())
		}
		summary := string(allView.Result.Summary)
		if strings.Count(summary, `"match":"exact"`) != 2 || !strings.Contains(summary, `"namespace":"prod"`) ||
			!strings.Contains(summary, `"namespace":"other"`) || strings.Contains(summary, "api-prefix") {
			t.Fatalf("unexpected wildcard candidate receipt: %s", summary)
		}
		return
	}
	scaleBody := fmt.Sprintf(`{"claimGeneration":1,"toolCallId":"request.scale-write.1","executionSpec":{"toolName":"scale_deployment","toolVersion":"1","arguments":{"namespace":"prod","name":"api","replicas":3,"observationId":%q}}}`, proposal.ExecutionID)
	if wrong := send("wrong-target", strings.Replace(scaleBody, `"api"`, `"other"`, 1)); wrong.Code != 409 {
		t.Fatalf("observation reused across targets: %d %s", wrong.Code, wrong.Body)
	}
	scaleResponse := send("scale", scaleBody)
	var scale struct{ Data store.RunExecutionProposal }
	must(json.Unmarshal(scaleResponse.Body.Bytes(), &scale))
	if scaleResponse.Code != 200 || scale.Data.Status != "pending_approval" || scale.Data.ApprovalID == "" {
		t.Fatalf("scale approval missing: %d %s", scaleResponse.Code, scaleResponse.Body)
	}
	replayedScale, err := api.ProposeDeploymentScale(ctx, "scale-client", "run", 1, "request.scale-write.1", "prod", "api", proposal.ExecutionID, 3)
	must(err)
	if replayedScale.ApprovalID != scale.Data.ApprovalID || replayedScale.ExecutionID != scale.Data.ExecutionID {
		t.Fatal("scale replay changed approval binding")
	}
	frozen, err := db.(executioncontrol.Store).GetCanonicalExecution(ctx, scale.Data.ExecutionID)
	must(err)
	if !strings.Contains(frozen.Target, `"uid":"observed-uid"`) || !strings.Contains(frozen.Target, `"resourceVersion":"42"`) {
		t.Fatalf("write missing frozen observation: %s", frozen.Target)
	}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"request","type":"function","function":{"name":"kubectl","arguments":"{\"command\":\"kubectl scale deployment/api --replicas=3 -n prod\"}"}}]},"finish_reason":"tool_calls"}]}`))
	}))
	defer model.Close()
	cfg := &config.Config{}
	cfg.LLM.ModelProfiles = []config.ModelProfile{{ID: "model", Model: "test", Endpoint: model.URL, ContextWindow: 128000, MaxTokens: 4096}}
	engine := agentruntime.GeneralEngine{API: api, Config: cfg, Checkpoints: RuntimeClient{Origin: server.URL, HTTP: client}}
	claim := controlclient.RunClaim{RunID: "run", OwnerType: "session", OwnerID: "session", ModelID: "model", ClaimGeneration: 1, Skills: json.RawMessage("[]"), Input: json.RawMessage(`{"mode":"cluster","query":"将 prod/api 扩至 3 副本"}`)}
	// Exercise the same lease renewal as the real Runtime while the model
	// loop performs multiple MySQL-backed control calls.
	renewCtx, stopRenew := context.WithCancel(ctx)
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				_, _ = api.RenewRun(renewCtx, rand.Text(), "run", 1)
			}
		}
	}()
	t.Logf("worker context before model continuation: %v", workerCtx.Err())
	waiting, err := engine.Resume(ctx, claim, controlclient.RunCheckpoint{State: json.RawMessage("{}")})
	stopRenew()
	<-renewed
	must(err)
	if !waiting.Waiting || waiting.Cursor < 1 {
		snapshot, readErr := db.(store.ChatStore).ChatSnapshot(ctx, "session", 200)
		if readErr == nil {
			for _, item := range snapshot.Items {
				if item.Tool != nil {
					t.Logf("tool diagnostic name=%s code=%s status=%s", item.Tool.Name, item.Tool.ErrorCode, item.Tool.Status)
				}
			}
		}
		t.Logf("worker context after continuation: %v", workerCtx.Err())
		t.Fatalf("runtime did not suspend: %+v", waiting)
	}
	// The model's kubectl call has its own durable identity, distinct from
	// the earlier direct scale proposal used to verify observation binding.
	// Waiting releases the Runtime claim. Its old identity must not read the
	// checkpoint until a new claim is granted. Inspect API-owned facts here.
	if _, err := api.ReadCheckpoint(ctx, "released-holder", "run", 1); err == nil {
		t.Fatal("released Runtime read a waiting checkpoint")
	}
	snapshot, err := db.(store.ChatStore).ChatSnapshot(ctx, "session", 100)
	must(err)
	originalApproval := scale.Data.ApprovalID
	var modelApprovalID string
	var cardRevision uint64
	for _, item := range snapshot.Items {
		if item.Interaction != nil && item.Interaction.Kind == sse.InteractionApproval && item.Interaction.InteractionID != originalApproval {
			modelApprovalID = item.Interaction.InteractionID
			cardRevision = item.Interaction.Revision
		}
	}
	if modelApprovalID == "" {
		t.Fatal("model approval card missing")
	}
	approval, err := db.(store.TaskApprovalStore).GetApproval(ctx, modelApprovalID)
	must(err)
	if len(approval.ExecutionIDs) != 1 {
		t.Fatal("unexpected model approval execution count")
	}
	modelExecution, err := db.(executioncontrol.Store).GetCanonicalExecution(ctx, approval.ExecutionIDs[0])
	must(err)
	scale.Data = store.RunExecutionProposal{ApprovalID: modelApprovalID, ExecutionID: modelExecution.ExecutionID, SpecDigest: modelExecution.SpecDigest}
	replayedScale = controlclient.RunExecutionProposal{ApprovalID: modelApprovalID, ExecutionID: modelExecution.ExecutionID, SpecDigest: modelExecution.SpecDigest}
	ledger := db.(store.CanonicalExecutionStore)
	premature, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", "other", time.Minute)
	must(err)
	if premature != nil {
		t.Fatal("scale was claimable before approval")
	}
	events, err := db.(store.ChatStore).ChatEventsAfter(ctx, "session", 0, 10)
	must(err)
	approvalEvents := 0
	for _, event := range events {
		if event.EventType == sse.EventInteractionUpdated {
			raw, err := json.Marshal(event.Data)
			must(err)
			var data sse.InteractionUpdatedData
			must(json.Unmarshal(raw, &data))
			if data.Interaction != nil && data.Interaction.InteractionID == scale.Data.ApprovalID {
				approvalEvents++
			}
		}
	}
	if approvalEvents != 1 {
		t.Fatalf("expected one approval card, got %d", approvalEvents)
	}
	decisions := db.(interface {
		DecideRunApproval(context.Context, string, string, string, string, uint64) error
	})
	decide := func(revision uint64) error {
		return decisions.DecideRunApproval(ctx, "session", user.ID, scale.Data.ApprovalID, "yes", revision)
	}
	if decide(cardRevision+1) == nil {
		t.Fatal("stale approval revision accepted")
	}
	must(decide(cardRevision))
	if decide(cardRevision) == nil {
		t.Fatal("duplicate decision accepted")
	}
	replacementLeaf, replacementKey := f.issue(t, "spiffe://test.internal/api/runtime/runtime2", time.Now().Add(time.Hour))
	replacementTransport := client.Transport.(*http.Transport).Clone()
	defer replacementTransport.CloseIdleConnections()
	replacementTransport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{replacementLeaf.Raw}, PrivateKey: replacementKey}}
	replacementClient := *client
	replacementClient.Transport = replacementTransport
	replacementAPI, err := controlclient.New(server.URL, &replacementClient)
	must(err)
	resumed, err := replacementAPI.ClaimRun(ctx, "resume", "runtime2", 0)
	must(err)
	if resumed == nil || resumed.ClaimGeneration != 2 {
		t.Fatalf("approval did not resume original run: %+v", resumed)
	}
	if _, err := api.ReadCheckpoint(ctx, "former-holder", "run", resumed.ClaimGeneration); err == nil {
		t.Fatal("former Runtime identity read the replacement checkpoint")
	}
	recovered, err := replacementAPI.ReadCheckpoint(ctx, "recover", "run", resumed.ClaimGeneration)
	must(err)
	if !bytes.Contains(recovered.State, []byte(scale.Data.ExecutionID)) {
		t.Fatalf("execution reference lost on recovery: %s", recovered.State)
	}
	disabledSession, err := db.Sessions().Get(ctx, "session")
	must(err)
	disabledSession.ID = "disabled-session"
	must(db.Sessions().Create(ctx, disabledSession))
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "disabled-run", SessionID: disabledSession.ID, TurnID: "disabled-turn",
		Status: "pending", Input: `{"disabledTools":["get_deployment"]}`, Skills: "[]"}))
	disabledClaim, err := replacementAPI.ClaimRun(ctx, "claim-disabled", "runtime2", 0)
	must(err)
	if disabledClaim == nil || disabledClaim.RunID != "disabled-run" {
		t.Fatalf("missing disabled-tool run: %+v", disabledClaim)
	}
	_, err = replacementAPI.ProposeDeploymentRead(ctx, "disabled-read", disabledClaim.RunID, disabledClaim.ClaimGeneration, "read", "prod", "api")
	var denied *controlclient.APIError
	if !errors.As(err, &denied) || denied.Code != "PERMISSION_DENIED" {
		t.Fatalf("disabled Deployment tool was not denied: %v", err)
	}
	for workerCtx.Err() == nil {
		writeView, err := replacementAPI.ReadRunExecution(workerCtx, rand.Text(), "run", resumed.ClaimGeneration, replayedScale)
		must(err)
		if writeView.Result != nil {
			if writeView.Status != "succeeded" || writes.Load() != 1 {
				t.Fatalf("scale status %s, writes %d, summary %s", writeView.Status, writes.Load(), writeView.Result.Summary)
			}
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatal("no scale result after approval")
}

func TestRuntimeDeltaRelayMySQL(t *testing.T) {
	st := openControlMySQL(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(st.Users(), st.Roles()).Bootstrap(ctx, "test-only-password"))
	user, err := st.Users().GetByUsername(ctx, "admin")
	must(err)
	must(st.Sessions().Create(ctx, &session.Session{ID: "chat", UserID: user.ID}))
	f := newFixtureWithStore(t, st)
	runtimeService := &executioncontrol.RuntimeService{Store: st.(executioncontrol.RuntimeStore), Authorizer: authz.New(st)}
	f.h.runtime = runtimeService
	peer := newFixtureWithStore(t, st)
	peer.h.runtime = runtimeService
	runtimePrincipal := "spiffe://test.internal/api/runtime/runtime1"
	runtimeCert, _ := f.issue(t, runtimePrincipal, time.Now().Add(time.Hour))
	apiCert, _ := peer.issue(t, "spiffe://test.internal/api/api/api1", time.Now().Add(time.Hour))
	runs := st.(store.TaskRunStore)
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "chat", TurnID: "turn", Status: "pending", Input: "{}", Skills: "[]"}))
	claim, err := runs.ClaimRun(ctx, holderID(Identity{Principal: runtimePrincipal}), time.Minute)
	must(err)
	must(runs.StartRun(ctx, claim.Fence))
	request := func(path string, body []byte, leaf, ca *x509.Certificate) *http.Request {
		req, err := http.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		must(err)
		req.Header.Set("X-Request-ID", "request")
		req.Header.Set("Content-Type", "application/json")
		req.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, ca}}}
		return req
	}
	var delivered []sse.RuntimeDelta
	peer.h.SetRuntimeDeltaPublisher(func(_ context.Context, sessionID string, d sse.RuntimeDelta) {
		if sessionID != "chat" || d.TurnID != "turn" {
			t.Fatalf("relay destination: %s %+v", sessionID, d)
		}
		delivered = append(delivered, d)
	})
	f.h.SetRuntimeDeltaPublisher(func(context.Context, string, sse.RuntimeDelta) {})
	f.h.runtimeRelay = func(_ context.Context, event RuntimeRelay) {
		data, err := json.Marshal(event)
		must(err)
		res := perform(peer.h, request("/internal/v1/runtime-stream/relay", data, apiCert, peer.ca))
		if res.Code != http.StatusAccepted {
			t.Fatalf("relay returned %d %s", res.Code, res.Body)
		}
	}
	path := "/internal/v1/runs/run/stream"
	body := []byte(`{"claimGeneration":1,"seq":1,"frame":{"event_type":"message.delta","data":{"message_id":"m","part_id":"p","index":0,"delta":" hello "}}}`)
	res := perform(f.h, request(path, body, runtimeCert, f.ca))
	if res.Code != http.StatusAccepted || len(delivered) != 1 || delivered[0].Delta.Delta != " hello " {
		t.Fatalf("stream returned %d %s, delivered %+v", res.Code, res.Body, delivered)
	}
	stale := bytes.Replace(body, []byte(`"claimGeneration":1`), []byte(`"claimGeneration":2`), 1)
	res = perform(f.h, request(path, stale, runtimeCert, f.ca))
	if res.Code != http.StatusConflict || len(delivered) != 1 {
		t.Fatalf("stale holder forwarded: %d %s", res.Code, res.Body)
	}
	events, err := st.(store.ChatStore).ChatEventsAfter(ctx, "chat", 0, 10)
	must(err)
	if len(events) != 0 {
		t.Fatalf("transient relay wrote durable events: %+v", events)
	}
	blob, err := objectstore.NewDir(t.TempDir(), "k8sai", maxExecutionOutput)
	must(err)
	backend := blob.(interface {
		Ensure(context.Context) error
		Close() error
	})
	must(backend.Ensure(ctx))
	t.Cleanup(func() { _ = backend.Close() })
	f.h.SetExecutionOutputStorage(st.(store.ExecutionOutputStore), blob)
	f.h.control = &executioncontrol.Service{Store: st.(executioncontrol.Store)}
	ledger := st.(store.CanonicalExecutionStore)
	must(ledger.CreateCanonicalExecution(ctx, store.ExecutionSpec{ExecutionID: "execution", SessionID: "chat",
		RunID: "run", ToolCallID: "call", ActorID: user.ID, ExecutorType: "cluster_tool", SpecDigest: "digest",
		Arguments: "{}", Target: "{}", IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}, "approved"))
	execution, err := ledger.ClaimCanonicalExecution(ctx, "cluster_tool", holderID(Identity{Principal: "spiffe://test.internal/api/tool-executor/worker"}), time.Minute)
	must(err)
	_, err = ledger.IssueExecutionPermit(ctx, execution.Fence, "permit", "digest", "")
	must(err)
	_, err = ledger.ConsumeExecutionPermit(ctx, execution.Fence, "permit", "dispatch")
	must(err)
	must(ledger.StartCanonicalExecution(ctx, execution.Fence, "permit", "dispatch", "", ""))
	upload := request("/internal/v1/executions/execution/output", []byte(`{"password":"fixture-value","stdout":"evidence"}`), f.leaf, f.ca)
	upload.Header.Set("Content-Type", "text/plain")
	upload.Header.Set("X-Claim-Generation", "1")
	stored := perform(f.h, upload)
	if stored.Code != http.StatusCreated {
		t.Fatalf("output upload returned %d: %s", stored.Code, stored.Body)
	}
	var out struct{ Data struct{ OutputRef string } }
	must(json.Unmarshal(stored.Body.Bytes(), &out))
	if out.Data.OutputRef == "" {
		t.Fatal("output reference missing")
	}
	_, err = ledger.SubmitExecutionResult(ctx, execution.Fence, store.ExecutionResult{
		ResultID: "result", Status: "succeeded", Summary: "{}", EvidenceRefs: "[]", OutputRef: out.Data.OutputRef})
	must(err)
	reader := request("/internal/v1/runs/run/executions/execution/output?claimGeneration=1", nil, runtimeCert, f.ca)
	reader.Method = http.MethodGet
	read := perform(f.h, reader)
	if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), "evidence") ||
		!strings.Contains(read.Body.String(), "[REDACTED]") || strings.Contains(read.Body.String(), "fixture-value") {
		t.Fatalf("output read failed or exposed sensitive data: status=%d", read.Code)
	}

}
