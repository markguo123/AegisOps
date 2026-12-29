package controlapi

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/skills"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestRuntimeSkillReadsRequireLiveClaimAndEnabledSkill(t *testing.T) {
	testRuntimeSkillReads(t, newFixture(t))
}

func TestRuntimeSkillReadsMySQL(t *testing.T) {
	testRuntimeSkillReads(t, newFixtureWithStore(t, openControlMySQL(t)))
}

func testRuntimeSkillReads(t *testing.T, f *fixture) {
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
	user, err := db.Users().GetByUsername(ctx, "admin")
	must(err)
	must(db.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}))
	must(db.Sessions().Create(ctx, &session.Session{
		ID: "session", UserID: user.ID, Mode: session.ModeCluster, Cluster: "cluster",
		Coverage: json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"prod","Actions":["read"]}]}`),
	}))
	record := &store.Skill{
		Name: "runtime-test", Source: string(skills.SourceCustom), Enabled: true,
		Spec: skills.Skill{Type: skills.TypeProcedural, Source: skills.SourceCustom, Name: "runtime-test",
			Domain: "network", Version: "1.0.0", Description: "Read-only test methodology", Body: "runtime-skill-body-marker"},
	}
	must(db.Skills().Upsert(ctx, record))
	runs := db.(store.TaskRunStore)
	must(runs.CreateRun(ctx, store.RunSpec{RunID: "run", SessionID: "session", TurnID: "turn", Status: "pending",
		Input: `{"mode":"cluster","query":"diagnose"}`, Skills: `["runtime-test"]`}))
	f.h.runtime = &executioncontrol.RuntimeService{Store: db.(executioncontrol.RuntimeStore), Authorizer: authz.New(db)}
	const principal = "spiffe://test.internal/api/runtime/runtime1"
	leaf, _ := f.issue(t, principal, time.Now().Add(time.Hour))
	call := func(body, key, path string) *http.Request {
		req := f.request(body, key, path)
		req.Method = http.MethodPost
		req.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
		return req
	}
	for _, tc := range []struct {
		capability string
		status     int
	}{
		{"agent.chat.v1", 204},
		{"agent.chat.skills.v1", 200},
	} {
		request := call(`{"workerId":"runtime1","capabilities":["`+tc.capability+`"],"waitSeconds":0}`, tc.capability, "/internal/v1/runs/claims")
		if response := perform(f.h, request); response.Code != tc.status {
			t.Fatalf("claim %s: %d %s", tc.capability, response.Code, response.Body)
		}
	}

	for _, tc := range []struct {
		name, body, contains string
		status               int
		disable              bool
	}{
		{"list", `{"claimGeneration":1,"tool":"list_skills"}`, "runtime-test", 200, false},
		{"fetch", `{"claimGeneration":1,"tool":"fetch_skill","name":"runtime-test"}`, "runtime-skill-body-marker", 200, false},
		{"preload", `{"claimGeneration":1,"tool":"preload_skills"}`, "runtime-skill-body-marker", 200, false},
		{"stale", `{"claimGeneration":2,"tool":"fetch_skill","name":"runtime-test"}`, "REVISION_CONFLICT", 409, false},
		{"disabled-preload", `{"claimGeneration":1,"tool":"preload_skills"}`, "SKILL_UNAVAILABLE", 200, true},
		{"disabled", `{"claimGeneration":1,"tool":"fetch_skill","name":"runtime-test"}`, "不存在或未启用", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disable {
				record.Enabled = false
				must(db.Skills().Upsert(ctx, record))
			}
			req := call(tc.body, "skill-"+tc.name, "/internal/v1/runs/run/skills")
			response := perform(f.h, req)
			if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.contains) ||
				tc.name != "fetch" && tc.name != "preload" && strings.Contains(response.Body.String(), "runtime-skill-body-marker") {
				t.Fatalf("unexpected Skill response: %d %s", response.Code, response.Body)
			}
		})
	}
}
