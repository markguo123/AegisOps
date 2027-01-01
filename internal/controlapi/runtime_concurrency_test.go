package controlapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/agentruntime"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestRuntimeConcurrentSessionsSQLite(t *testing.T) {
	f := newFixture(t)
	testRuntimeConcurrentSessions(t, f.store.(store.Store))
}
func TestRuntimeConcurrentSessionsMySQL(t *testing.T) {
	testRuntimeConcurrentSessions(t, openControlMySQL(t))
}
func testRuntimeConcurrentSessions(t *testing.T, db store.Store) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"))
	user, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	create := func(id string, mode session.Mode, query string) {
		t.Helper()
		must(db.Sessions().Create(ctx, &session.Session{ID: id, UserID: user.ID, Mode: mode}))
		must(db.Turns().Create(ctx, &session.Turn{ID: id, SessionID: id, UserID: user.ID, Status: session.TurnPending}))
		input, _ := json.Marshal(map[string]string{"mode": string(mode), "query": query})
		must(db.(store.TaskRunStore).CreateRun(ctx, store.RunSpec{RunID: id, SessionID: id, TurnID: id, Status: "pending", Input: string(input), Skills: "[]", ModelID: "model"}))
	}
	var first sync.Once
	blocked := make(chan struct{})
	release := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 0 && body.Messages[len(body.Messages)-1].Content == "block" {
			first.Do(func() { close(blocked) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"completed"},"finish_reason":"stop"}]}`))
	}))
	defer model.Close()
	cfg := &config.Config{Agent: config.AgentConfig{Timeout: 45 * time.Second}}
	cfg.LLM.ModelProfiles = []config.ModelProfile{{ID: "model", Model: "test", Endpoint: model.URL, ContextWindow: 128000, MaxTokens: 4096}}
	f := newFixtureWithStore(t, db)
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authz.New(db)}
	leaf, key := f.issue(t, "spiffe://test.internal/api/runtime/runtime1", time.Now().Add(time.Hour))
	apiServer := httptest.NewUnstartedServer(f.h)
	apiServer.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	apiServer.StartTLS()
	defer apiServer.Close()
	client := apiServer.Client()
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{leaf.Raw, f.ca.Raw}, PrivateKey: key}}
	api, err := controlclient.New(apiServer.URL, client)
	must(err)
	engine := &agentruntime.GeneralEngine{Config: cfg, API: api, Checkpoints: RuntimeClient{Origin: apiServer.URL, HTTP: client}}
	runner, err := agentruntime.New(api, "runtime1", engine, agentruntime.RunnerOptions{Concurrency: 2})
	must(err)
	create("blocked", session.ModeCluster, "block")
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(ctx) }()
	defer func() {
		close(release)
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("runtime failed to stop")
		}
	}()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal("cluster run never entered model")
	}
	create("short", session.ModeGeneral, "hello")
	f.h.Notify("runtime")
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		view, err := db.(store.RuntimeAPIStore).GetRunSnapshot(ctx, "short")
		must(err)
		if view.Status == "succeeded" {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("general run starved")
		}
	}
	view, err := db.(store.RuntimeAPIStore).GetRunSnapshot(ctx, "blocked")
	must(err)
	if view.Status != "running" && view.Status != "claimed" {
		t.Fatalf("long run was unexpectedly released: %s", view.Status)
	}
	events, err := db.(store.ChatStore).ChatEventsAfter(ctx, "short", 0, 100)
	must(err)
	raw, _ := json.Marshal(events)
	if !bytes.Contains(raw, []byte("completed")) || !bytes.Contains(raw, []byte(`"status":"done"`)) {
		t.Fatal("no durable output")
	}
}
