package sessionapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestEnvironmentSummaryOwnerScopeAndRedaction(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	role := &store.Role{ID: "summary-user", Name: "user"}
	if err := st.Roles().Create(ctx, role); err != nil {
		t.Fatal(err)
	}
	user := &store.User{ID: "owner", Username: "owner", Status: "active", RoleID: role.ID}
	if err := st.Users().Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	if err := st.Clusters().Create(ctx, &store.Cluster{ID: "c1", Name: "test"}); err != nil {
		t.Fatal(err)
	}
	grants := authz.New(st)
	if _, err := grants.CreateResourceGrant(ctx, authz.ResourceGrantRequest{
		UserID: user.ID, ClusterID: "c1", ScopeType: "namespace", Namespaces: []string{"test"}, Actions: []string{"read"},
	}, user.ID); err != nil {
		t.Fatal(err)
	}
	chat := newFakeChat()
	chat.sessions["source"] = &session.Session{ID: "source", UserID: user.ID, Mode: session.ModeGeneral}
	capture := &auditCapture{}
	server := New(chat, "model").WithPlatformAccess(&service.PlatformAccess{Grants: grants}).WithAudit(capture.sink)
	handler := server.AuthenticatedHandler(func(_ context.Context, token string) (*store.User, *store.Role, error) {
		return &store.User{ID: token}, role, nil
	})
	for _, test := range []struct {
		name, user, body string
		code             int
	}{
		{"preview", "owner", `{"clusterId":"c1","summary":"检查发布，token=sample-test-secret"}`, http.StatusOK},
		{"confirm", "owner", `{"clusterId":"c1","summary":"检查发布，[REDACTED]","confirm":true}`, http.StatusOK},
		{"wrong target", "owner", `{"clusterId":"unknown","summary":"检查发布","confirm":true}`, http.StatusForbidden},
		{"wrong owner", "other", `{"clusterId":"c1","summary":"检查发布"}`, http.StatusNotFound},
		{"extra context", "owner", `{"clusterId":"c1","summary":"检查发布","evidence":"forged"}`, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/source/environment-summary", strings.NewReader(test.body))
			req.Header.Set("Authorization", "Bearer "+test.user)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != test.code || strings.Contains(response.Body.String(), "sample-test-secret") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if test.code == http.StatusOK && !strings.Contains(response.Body.String(), "[REDACTED]") {
				t.Fatal("response lacks redaction marker")
			}
		})
	}
}
