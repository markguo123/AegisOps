package controlapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/objectstore"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestRuntimeDeltaRelayMySQL(t *testing.T) {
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
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Migrate(ctx))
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
