package controlapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/agentruntime"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sessionapi"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestRuntimeMessageFlowRunnerSQLite(t *testing.T) {
	f := newFixture(t)
	testRuntimeMessageFlowRunner(t, f.store.(store.Store))
}
func TestRuntimeMessageFlowRunnerMySQL(t *testing.T) {
	testRuntimeMessageFlowRunner(t, openControlMySQL(t))
}

func testRuntimeMessageFlowRunner(t *testing.T, db store.Store) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	owner, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	f := newFixtureWithStore(t, db)
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authz.New(db)}
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	leaf, key := f.issue(t, "spiffe://test.internal/api/runtime/runtime1", time.Now().Add(time.Hour))
	claimWait := make(chan struct{}, 8)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/claims") {
			select {
			case claimWait <- struct{}{}:
			default:
			}
		}
		if strings.HasSuffix(r.URL.Path, "/executions") {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":{"code":"POLICY_DENIED"}}`)
			return
		}
		f.h.ServeHTTP(w, r)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	server.StartTLS()
	defer server.Close()
	httpClient := server.Client()
	httpClient.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{leaf.Raw, f.ca.Raw}, PrivateKey: key}}
	api, err := controlclient.New(server.URL, httpClient)
	must(err)
	var models atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if models.Add(1) == 1 {
			for i := 0; i < 80; i++ {
				fmt.Fprintln(w, `data: {"choices":[{"delta":{"reasoning_content":"可展示分析。"}}]}`)
			}
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"开始查询。"}}]}`)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call1","type":"function","function":{"name":"scan_cluster","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
		} else {
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"最终结论。"},"finish_reason":"stop"}]}`)
		}
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer model.Close()
	cfg := &config.Config{LLM: config.LLMConfig{Stream: true, ModelProfiles: []config.ModelProfile{{ID: "model", Model: "model", Endpoint: model.URL}}}}
	engine := &agentruntime.GeneralEngine{Config: cfg, API: api, Checkpoints: RuntimeClient{Origin: server.URL, HTTP: httpClient}}
	runner, err := agentruntime.New(api, "runtime1", engine)
	must(err)
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(ctx) }()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("runner failed to stop")
		}
	}()
	select {
	case <-claimWait:
	case <-ctx.Done():
		t.Fatal("runner never started claim")
	}
	// General send-message exercises the production wake callback, while the
	// cluster run below checks multi-round messages against the same mTLS API.
	must(db.Sessions().Create(ctx, &session.Session{ID: "flow", UserID: owner.ID, Mode: session.ModeCluster}))
	must(db.Turns().Create(ctx, &session.Turn{ID: "flow", SessionID: "flow", UserID: owner.ID, Status: session.TurnPending}))
	must(db.(store.TaskRunStore).CreateRun(ctx, store.RunSpec{RunID: "flow", SessionID: "flow", TurnID: "flow", Status: "pending", ModelID: "model", Skills: "[]", Input: `{"mode":"cluster","query":"test"}`}))
	// Fixture-only notification for the directly inserted cluster run.
	f.h.Notify("runtime")
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("tool never entered")
	}
	snapshot, err := db.(store.ChatStore).ChatSnapshot(ctx, "flow", 10)
	must(err)
	var process *sse.Message
	for _, item := range snapshot.Items {
		if item.Message != nil {
			process = item.Message
			break
		}
	}
	if process == nil || len(process.Parts) != 2 || !strings.Contains(process.Parts[1].Text, "可展示分析") {
		t.Fatal("reasoning missing while tool blocked")
	}
	if process.Purpose != sse.PurposeCommentary {
		t.Fatal("tool preamble not commentary")
	}
	close(release)
	waitDone := func(run string) {
		t.Helper()
		for {
			v, err := db.(store.RuntimeAPIStore).GetRunSnapshot(ctx, run)
			must(err)
			if v.Status == "succeeded" {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("run not finished: %s", v.Status)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitDone("flow")
	snapshot, err = db.(store.ChatStore).ChatSnapshot(ctx, "flow", 10)
	must(err)
	var messages []*sse.Message
	for _, item := range snapshot.Items {
		if item.Message != nil {
			messages = append(messages, item.Message)
		}
	}
	if len(messages) != 2 || messages[0].MessageID == messages[1].MessageID || messages[1].Purpose != sse.PurposeFinal || messages[1].Parts[0].Text != "最终结论。" {
		t.Fatalf("mixed or duplicate model messages: %+v", messages)
	}
	must(db.Sessions().Create(ctx, &session.Session{ID: "wake", UserID: owner.ID, Mode: session.ModeGeneral}))
	chat := service.NewChatWithStoreAndConfig(cfg, db)
	web := sessionapi.New(chat, "model").WithChatRuntime(db.(interface {
		CancelRuntimeChatRun(context.Context, string, string) error
	}).CancelRuntimeChatRun)
	web.SetRuntimeWake(func() { f.h.Notify("runtime") })
	handler := web.AuthenticatedHandler(func(context.Context, string) (*store.User, *store.Role, error) { return owner, &store.Role{}, nil })
	request := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/wake/send-message", strings.NewReader(`{"query":"hello","modelId":"model"}`))
	request.Header.Set("Authorization", "Bearer test-token")
	request.Header.Set("Idempotency-Key", "wake")
	started := time.Now()
	response := perform(handler, request)
	var accepted struct{ TurnID string }
	must(json.Unmarshal(response.Body.Bytes(), &accepted))
	if response.Code != 202 || accepted.TurnID == "" {
		t.Fatalf("send failed: %d", response.Code)
	}
	waitDone("run-" + accepted.TurnID)
	if time.Since(started) > 2*time.Second {
		t.Fatal("send-message waited for claim long-poll timeout")
	}
}
