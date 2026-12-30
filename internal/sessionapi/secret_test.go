package sessionapi

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecretRevealScopeAndAudit(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	users := auth.New(st.Users(), st.Roles())
	if err = users.Bootstrap(ctx, "admin-password"); err != nil {
		t.Fatal(err)
	}
	roles, _ := st.Roles().List(ctx)
	var role *store.Role
	for _, r := range roles {
		if r.Name == "user" {
			role = r
		}
	}
	if role == nil {
		t.Fatal("user role missing")
	}
	user, err := users.CreateUser(ctx, auth.CreateUserRequest{Username: "reader", Password: "password-123", RoleID: role.ID})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	cipher, _ := cluster.NewCipher(make([]byte, 32))
	if err = st.Clusters().Create(ctx, &store.Cluster{ID: "c", Name: "test"}); err != nil {
		t.Fatal(err)
	}
	grants := authz.New(st)
	if _, err = grants.CreateResourceGrant(ctx, authz.ResourceGrantRequest{UserID: user.ID, ClusterID: "c", ScopeType: "namespace", Namespaces: []string{"team"}, Actions: []string{"read"}}, user.ID); err != nil {
		t.Fatal(err)
	}
	access, _ := grants.EffectiveAccess(ctx, user.ID, "c")
	coverage, _ := json.Marshal(access.Coverage())
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: user.ID, Cluster: "c", Coverage: coverage}
	s := New(chat, "model").WithPlatformAccess(&service.PlatformAccess{Grants: grants, Clusters: cluster.New(st.Clusters(), st.Credentials(), cipher)})
	s.WithRemoteSecretReveal(func(_ context.Context, sessionID, actor, hash, namespace, name string, keys []string) (map[string][]byte, error) {
		calls++
		if sessionID != "s" || actor != user.ID || namespace != "team" || name != "db" || len(keys) != 1 || keys[0] != "password" {
			t.Fatal("remote reveal target binding changed")
		}
		return map[string][]byte{"password": []byte("hunter2")}, nil
	})
	capture := &auditCapture{}
	s.WithAudit(capture.sink)
	handler := s.AuthenticatedHandler(func(context.Context, string) (*store.User, *store.Role, error) { return user, role, nil })
	for _, test := range []struct {
		ns     string
		status int
	}{{"other", 403}, {"team", 200}} {
		req := httptest.NewRequest("POST", "/api/v1/sessions/s/secret/reveal", strings.NewReader(fmt.Sprintf(`{"namespace":%q,"name":"db","keys":["password"]}`, test.ns)))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != test.status {
			t.Fatalf("status=%d want=%d body=%s", rec.Code, test.status, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store, private" {
			t.Fatal("missing no-store")
		}
		if test.status == 200 && !strings.Contains(rec.Body.String(), "hunter2") {
			t.Fatal("authorized plaintext missing")
		}
	}
	if calls != 1 {
		t.Fatalf("unauthorized request reached remote reveal: %d", calls)
	}
	// A disconnected Gateway must not fall back to API target credentials.
	s.WithRemoteSecretReveal(nil)
	req := httptest.NewRequest("POST", "/api/v1/sessions/s/secret/reveal", strings.NewReader(`{"namespace":"team","name":"db","keys":["password"]}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 503 || calls != 1 || strings.Contains(rec.Body.String(), "hunter2") {
		t.Fatalf("missing remote channel fell back: %d %s", rec.Code, rec.Body)
	}
	raw, _ := json.Marshal(capture.eventsSnapshot())
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "aHVudGVyMg==") {
		t.Fatal("plaintext leaked into audit")
	}
}
