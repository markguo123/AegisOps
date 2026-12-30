package sessionapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/scanner"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type apiScriptedLLM struct {
	mu         sync.Mutex
	callCount  int
	forgeFirst bool
	answer     string
}

func (l *apiScriptedLLM) Chat(context.Context, llm.ChatRequest) (*llm.ChatResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.callCount++
	if l.forgeFirst && l.callCount == 1 {
		return &llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "forged-kubectl", Name: "kubectl", Arguments: json.RawMessage(`{"command":"get pods"}`)}}}, nil
	}
	return &llm.ChatResponse{Content: l.answer, Usage: llm.TokenUsage{PromptTokens: 4, CompletionTokens: 3, TotalTokens: 7}}, nil
}

func (l *apiScriptedLLM) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.callCount
}

type generalAPIEnv struct {
	srv         *httptest.Server
	st          store.Store
	llm         *apiScriptedLLM
	readerCalls atomic.Int32
	writerCalls atomic.Int32
	scanCalls   atomic.Int32
}

func newGeneralAPIEnv(t *testing.T, fl *apiScriptedLLM) *generalAPIEnv {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.LoadOptions{ConfigFile: cfgPath, NoEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg.LLM.ModelProfiles = []config.ModelProfile{{
		ID: "test-model", Name: "test-model", Model: "test-model",
		Endpoint: cfg.LLM.Endpoint, APIFormat: cfg.LLM.APIFormat,
		ContextWindow: cfg.Agent.ContextWindow, MaxTokens: cfg.LLM.MaxTokens,
	}}
	cfg.LLM.DefaultChatModel = "test-model"
	cfg.Agent.SessionDir = t.TempDir()
	cfg.Agent.AuditDir = t.TempDir()

	st, err := store.OpenSQLite(filepath.Join(dir, "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	env := &generalAPIEnv{st: st, llm: fl}
	failReader := func() (scanner.Reader, error) {
		env.readerCalls.Add(1)
		return nil, errors.New("unexpected cluster reader")
	}
	failWriter := func() (tools.WriteRunner, error) {
		env.writerCalls.Add(1)
		return nil, errors.New("unexpected cluster executor")
	}
	failScan := func() tools.ScanRunner {
		env.scanCalls.Add(1)
		return nil
	}
	chat := service.NewChatWithStore(cfg, failReader,
		func(llm.Options) llm.LLMClient { return fl },
		failScan, failWriter, st)
	s := withRuntimeFixture(New(chat, "test-model")).
		WithAudit(func(context.Context, store.AuditEvent) error { return nil })
	env.srv = httptest.NewServer(s.AuthenticatedHandler(ownershipResolver(
		map[string]string{
			"alice-token": "alice", "bob-token": "bob", "admin-token": "admin",
		},
		map[string][]string{"alice": nil, "bob": nil, "admin": {"*"}},
	)))
	t.Cleanup(env.srv.Close)
	return env
}

func doAuthedJSON(t *testing.T, method, url, token, body, idemKey string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func mustJSON(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func waitGeneralTimelineDone(t *testing.T, env *generalAPIEnv, token, sessionID string, wantTurns int) sse.Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, raw := doAuthedJSON(t, http.MethodGet, env.srv.URL+"/api/v1/sessions/"+sessionID+"/timeline", token, "", "")
		if status != http.StatusOK {
			t.Fatalf("timeline status=%d body=%s", status, raw)
		}
		var snap sse.Snapshot
		mustJSON(t, raw, &snap)
		done := len(snap.Turns) == wantTurns
		for _, turn := range snap.Turns {
			if turn.Status != sse.TurnDone {
				done = false
			}
		}
		if done {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeline did not settle: %s", raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readAuthedSnapshot(t *testing.T, url, token string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		line = strings.TrimPrefix(line, "data: ")
		if strings.Contains(line, "stream.snapshot") {
			return line
		}
	}
	t.Fatalf("no snapshot frame: %v", sc.Err())
	return ""
}

// HTTP presentation lifecycle with a simulated remote consumer.
// Real Runtime HTTP coverage lives in controlapi/TestGeneralAgentRuntimeSQLite.
func TestGeneralSessionHTTPZeroAuthLifecycleAndRecovery(t *testing.T) {
	env := newGeneralAPIEnv(t, &apiScriptedLLM{forgeFirst: true, answer: "这是尚未部署的 Deployment 和 Service 草稿。"})
	const query = "请帮我写 Deployment 和 Service"
	sessionsURL := env.srv.URL + "/api/v1/sessions"

	status, raw := doAuthedJSON(t, http.MethodPost, sessionsURL, "alice-token", `{"mode":"general"}`, "draft-1")
	if status != http.StatusOK {
		t.Fatalf("create general status=%d body=%s", status, raw)
	}
	var created session.Session
	mustJSON(t, raw, &created)
	if created.ID == "" || created.Mode != session.ModeGeneral || !created.PendingFirstTurn || created.UserID != "u-alice" {
		t.Fatalf("created = %+v", created)
	}
	status, raw = doAuthedJSON(t, http.MethodGet, sessionsURL, "alice-token", "", "")
	if status != http.StatusOK {
		t.Fatalf("list status=%d", status)
	}
	var list []map[string]any
	mustJSON(t, raw, &list)
	if len(list) != 0 {
		t.Fatalf("pending draft leaked into history: %+v", list)
	}
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL, "alice-token", `{"mode":"general"}`, "draft-1")
	if status != http.StatusOK {
		t.Fatalf("duplicate create status=%d body=%s", status, raw)
	}
	var duplicate session.Session
	mustJSON(t, raw, &duplicate)
	if duplicate.ID != created.ID {
		t.Fatalf("duplicate create id=%q want %q", duplicate.ID, created.ID)
	}
	if status, _ := doAuthedJSON(t, http.MethodPost, sessionsURL, "alice-token", `{"mode":"general","clusterId":"c"}`, "draft-1"); status != http.StatusBadRequest {
		t.Fatalf("general with target status=%d", status)
	}

	// Same draft key is scoped per user and cannot claim another user's session.
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL, "bob-token", `{"mode":"general"}`, "draft-1")
	if status != http.StatusOK {
		t.Fatalf("bob create status=%d body=%s", status, raw)
	}
	var bobSession session.Session
	mustJSON(t, raw, &bobSession)
	if bobSession.ID == created.ID || bobSession.UserID != "u-bob" {
		t.Fatalf("cross-user create = %+v", bobSession)
	}
	if status, _ := doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "bob-token", `{"query":"hi"}`, ""); status != http.StatusNotFound && status != http.StatusForbidden {
		t.Fatalf("cross-user send status=%d", status)
	}
	if status, _ := doAuthedJSON(t, http.MethodGet, sessionsURL+"/"+created.ID+"/timeline", "bob-token", "", ""); status != http.StatusNotFound {
		t.Fatalf("cross-user timeline status=%d", status)
	}
	if status, _ := doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/branch", "bob-token", `{"turnId":"t"}`, "branch-bob"); status != http.StatusNotFound {
		t.Fatalf("cross-user branch status=%d", status)
	}

	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"`+query+`"}`, "draft-1")
	if status != http.StatusAccepted {
		t.Fatalf("send status=%d body=%s", status, raw)
	}
	var accepted struct {
		SessionID string `json:"sessionId"`
		TurnID    string `json:"turnId"`
		Status    string `json:"status"`
		Duplicate bool   `json:"duplicate"`
	}
	mustJSON(t, raw, &accepted)
	if accepted.SessionID != created.ID || accepted.TurnID == "" || accepted.Status != string(session.TurnPending) || accepted.Duplicate {
		t.Fatalf("accepted = %+v", accepted)
	}
	snap := waitGeneralTimelineDone(t, env, "alice-token", created.ID, 1)
	if len(snap.Turns) != 1 || snap.Turns[0].TurnID != accepted.TurnID || snap.Turns[0].Input != query {
		t.Fatalf("snapshot turns = %+v", snap.Turns)
	}
	if env.llm.calls() != 2 {
		t.Fatalf("forged kubectl run should be denied then final answer; calls=%d", env.llm.calls())
	}
	if env.readerCalls.Load() != 0 || env.writerCalls.Load() != 0 || env.scanCalls.Load() != 0 {
		t.Fatalf("general mode constructed cluster deps reader=%d writer=%d scan=%d",
			env.readerCalls.Load(), env.writerCalls.Load(), env.scanCalls.Load())
	}
	toolDenied := false
	hasFinal := false
	for _, item := range snap.Items {
		if item.Tool != nil && item.Tool.Name == "kubectl" && item.Tool.Status == sse.ToolDenied {
			toolDenied = true
		}
		if item.Message != nil && item.Message.Purpose == sse.PurposeFinal && strings.Contains(item.Message.Text(), "尚未部署") {
			hasFinal = true
		}
	}
	if !toolDenied || !hasFinal {
		t.Fatalf("snapshot missing denial/final: toolDenied=%v final=%v items=%+v", toolDenied, hasFinal, snap.Items)
	}

	status, raw = doAuthedJSON(t, http.MethodGet, sessionsURL, "alice-token", "", "")
	if status != http.StatusOK {
		t.Fatalf("list status=%d", status)
	}
	list = nil
	mustJSON(t, raw, &list)
	if len(list) != 1 || list[0]["id"] != created.ID || list[0]["mode"] != "general" || list[0]["clusterId"] != nil {
		t.Fatalf("visible history = %+v", list)
	}

	// Duplicate first send returns original turn/status and never executes again.
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"`+query+`"}`, "draft-1")
	if status != http.StatusAccepted {
		t.Fatalf("duplicate send status=%d body=%s", status, raw)
	}
	mustJSON(t, raw, &accepted)
	if !accepted.Duplicate || accepted.TurnID != snap.Turns[0].TurnID || accepted.Status != string(session.TurnDone) {
		t.Fatalf("duplicate accepted = %+v", accepted)
	}
	if env.llm.calls() != 2 {
		t.Fatalf("duplicate send re-executed model: calls=%d", env.llm.calls())
	}
	if status, _ := doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"改变内容"}`, "draft-1"); status != http.StatusConflict {
		t.Fatalf("same key different query status=%d", status)
	}
	if status, _ := doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"`+query+`","modelId":"another-model"}`, "draft-1"); status != http.StatusConflict {
		t.Fatalf("same key different model status=%d", status)
	}
	if env.llm.calls() != 2 {
		t.Fatalf("conflicting duplicate reached model: calls=%d", env.llm.calls())
	}

	// A subsequent message uses an independent key and keeps the same mode.
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"再补充一个验证步骤"}`, "draft-2")
	if status != http.StatusAccepted {
		t.Fatalf("second message status=%d body=%s", status, raw)
	}
	var secondAccepted struct {
		TurnID string `json:"turnId"`
	}
	mustJSON(t, raw, &secondAccepted)
	if secondAccepted.TurnID == "" || secondAccepted.TurnID == snap.Turns[0].TurnID {
		t.Fatalf("second turn id = %+v", secondAccepted)
	}
	snap = waitGeneralTimelineDone(t, env, "alice-token", created.ID, 2)
	if status, _ := doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"x","mode":"cluster"}`, "draft-3"); status != http.StatusConflict {
		t.Fatalf("mode change on send status=%d", status)
	}

	// Protocol v2 snapshot restores the same visible turn history.
	snapshotFrame := readAuthedSnapshot(t, sessionsURL+"/"+created.ID+"/stream?protocol=2", "alice-token")
	if !strings.Contains(snapshotFrame, accepted.TurnID) || !strings.Contains(snapshotFrame, "尚未部署") {
		t.Fatalf("recovery snapshot missing history: %s", snapshotFrame)
	}

	// General mode allows same-mode branch, and the branch stays non-cluster.
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/branch", "alice-token",
		`{"turnId":"`+snap.Turns[0].TurnID+`"}`, "branch-1")
	if status != http.StatusCreated {
		t.Fatalf("general branch status=%d body=%s", status, raw)
	}
	var branch struct {
		SessionID string `json:"sessionId"`
	}
	mustJSON(t, raw, &branch)
	if branch.SessionID == "" {
		t.Fatalf("branch = %+v", branch)
	}
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/branch", "alice-token",
		`{"turnId":"`+snap.Turns[0].TurnID+`"}`, "branch-1")
	if status != http.StatusCreated {
		t.Fatalf("idempotent general branch status=%d body=%s", status, raw)
	}
	var branchAgain struct {
		SessionID string `json:"sessionId"`
	}
	mustJSON(t, raw, &branchAgain)
	if branchAgain.SessionID != branch.SessionID {
		t.Fatalf("branch retry id=%q want %q", branchAgain.SessionID, branch.SessionID)
	}
	status, raw = doAuthedJSON(t, http.MethodGet, sessionsURL+"/"+branch.SessionID+"/branch", "alice-token", "", "")
	if status != http.StatusOK || !strings.Contains(string(raw), created.ID) {
		t.Fatalf("branch origin status=%d body=%s", status, raw)
	}

	// General mode rejects approval, Secret reveal and active-run-only cancel.
	for _, tc := range []struct {
		method  string
		path    string
		body    string
		allowed []int
	}{
		{http.MethodPost, "/approve", `{"choice":"yes"}`, []int{http.StatusNotFound, http.StatusForbidden}},
		{http.MethodPost, "/secret/reveal", `{"namespace":"default","name":"db","keys":["password"]}`, []int{http.StatusForbidden}},
		{http.MethodPost, "/cancel", `{}`, []int{http.StatusConflict}},
	} {
		status, raw := doAuthedJSON(t, tc.method, sessionsURL+"/"+created.ID+tc.path, "alice-token", tc.body, "")
		ok := false
		for _, want := range tc.allowed {
			if status == want {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("%s status=%d body=%s", tc.path, status, raw)
		}
	}

	// Admin's own general conversation also never touches cluster dependencies.
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL, "admin-token", `{"mode":"general"}`, "admin-draft")
	if status != http.StatusOK {
		t.Fatalf("admin create status=%d body=%s", status, raw)
	}
	var adminSession session.Session
	mustJSON(t, raw, &adminSession)
	status, raw = doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+adminSession.ID+"/send-message", "admin-token",
		`{"query":"管理员通用咨询"}`, "admin-draft")
	if status != http.StatusAccepted {
		t.Fatalf("admin send status=%d body=%s", status, raw)
	}
	waitGeneralTimelineDone(t, env, "admin-token", adminSession.ID, 1)
	if env.readerCalls.Load() != 0 || env.writerCalls.Load() != 0 || env.scanCalls.Load() != 0 {
		t.Fatalf("admin general touched cluster deps reader=%d writer=%d scan=%d",
			env.readerCalls.Load(), env.writerCalls.Load(), env.scanCalls.Load())
	}

	// Deleting the source invalidates its create mapping; late retry must not recover old content.
	if status, _ := doAuthedJSON(t, http.MethodDelete, sessionsURL+"/"+created.ID, "alice-token", "", ""); status != http.StatusOK {
		t.Fatalf("delete status=%d", status)
	}
	if status, raw := doAuthedJSON(t, http.MethodPost, sessionsURL, "alice-token", `{"mode":"general"}`, "draft-1"); status != http.StatusConflict {
		t.Fatalf("late retry after delete status=%d body=%s", status, raw)
	}
	if status, raw := doAuthedJSON(t, http.MethodPost, sessionsURL+"/"+created.ID+"/send-message", "alice-token",
		`{"query":"`+query+`"}`, "draft-2"); status != http.StatusNotFound && status != http.StatusConflict {
		t.Fatalf("late send retry after delete status=%d body=%s", status, raw)
	}
}
