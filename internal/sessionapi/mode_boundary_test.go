package sessionapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type generalCreationChat struct{ *fakeChat }

func (c *generalCreationChat) NewGeneralSession(id, owner, model string) (*session.Session, error) {
	s := &session.Session{ID: id, UserID: owner, Mode: session.ModeGeneral, Model: model}
	c.mu.Lock()
	c.sessions[id] = s
	c.mu.Unlock()
	return s, nil
}

func TestGeneralSessionCreateAndTargetConflict(t *testing.T) {
	chat := &generalCreationChat{newFakeChat()}
	s := New(chat, "m").WithPlatformAccess(&service.PlatformAccess{})
	srv := httptest.NewServer(s.AuthenticatedHandler(ownershipResolver(map[string]string{"tok": "owner"}, nil)))
	defer srv.Close()
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"id":"g","mode":"general"}`, 200},
		{`{"id":"g","mode":"general"}`, 200},
		{`{"id":"g","mode":"general","clusterId":"c"}`, 400},
		{`{"id":"g","mode":"general","namespace":"ns"}`, 400},
		{`{"id":"g","mode":"cluster"}`, 400},
		{`{"mode":"unknown"}`, 400},
		{`{`, 400},
	} {
		req, _ := http.NewRequest("POST", srv.URL+"/api/v1/sessions", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("%s: %d want %d", tc.body, resp.StatusCode, tc.want)
		}
	}
	resp := authedRequest(t, "GET", srv.URL+"/api/v1/sessions", "tok")
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 0 {
		t.Fatalf("empty draft leaked to history: %+v", list)
	}
	chat.sessions["g"].AddMessage(session.Message{Role: "user", Content: "hello"})
	resp = authedRequest(t, "GET", srv.URL+"/api/v1/sessions", "tok")
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 1 || list[0]["mode"] != "general" {
		t.Fatalf("sent session missing: %+v", list)
	}
	for _, body := range []string{`{"query":"hello","mode":"cluster"}`, `{"query":"hello","clusterId":"c"}`} {
		req, _ := http.NewRequest("POST", srv.URL+"/api/v1/sessions/g/send-message", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 409 {
			t.Fatalf("mode conflict: %d", resp.StatusCode)
		}
	}
}

func TestPlatformInvalidSessionHiddenEvenFromAdmin(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["broken"] = &session.Session{ID: "broken", UserID: "u-admin", Name: "restricted-body-title"}
	s := New(chat, "m").WithPlatformAccess(&service.PlatformAccess{})
	s.WithAudit(func(context.Context, store.AuditEvent) error { return nil })
	srv := httptest.NewServer(s.AuthenticatedHandler(ownershipResolver(map[string]string{"tok": "admin"}, map[string][]string{"admin": {"*"}})))
	defer srv.Close()
	resp := authedRequest(t, "GET", srv.URL+"/api/v1/sessions", "tok")
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 0 {
		t.Fatalf("invalid record visible: %+v", list)
	}
	for _, path := range []string{"/timeline", "/stream?protocol=2"} {
		resp := authedRequest(t, "GET", srv.URL+"/api/v1/sessions/broken"+path, "tok")
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/sessions/broken/send-message", strings.NewReader(`{"query":"hello"}`))
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("send: %d", resp.StatusCode)
	}
}
