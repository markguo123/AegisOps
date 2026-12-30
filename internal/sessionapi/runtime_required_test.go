package sessionapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
)

func TestHTTPSendRequiresRuntimeBeforeReservation(t *testing.T) {
	for _, platform := range []bool{false, true} {
		name := "without-platform"
		if platform {
			name = "with-platform"
		}
		t.Run(name, func(t *testing.T) {
			chat := newFakeChat(service.ChatEvent{Type: service.ChatEventAnswer, Text: "must not run"})
			chat.sessions["s"] = &session.Session{ID: "s", UserID: "test-user", Mode: session.ModeGeneral}
			s := New(chat, "m")
			if platform {
				s.WithPlatformAccess(&service.PlatformAccess{})
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s/send-message", strings.NewReader(`{"query":"hello"}`))
			req.Header.Set("Authorization", "Bearer test")
			w := httptest.NewRecorder()
			s.AuthenticatedHandler(testPrincipal).ServeHTTP(w, req)
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Agent Runtime") {
				t.Fatalf("missing runtime: %d %s", w.Code, w.Body)
			}
			chat.mu.Lock()
			defer chat.mu.Unlock()
			if len(chat.turns) != 0 || len(chat.events) != 0 {
				t.Fatal("HTTP started a local conversation")
			}
		})
	}
}

func TestPlatformQueueWithoutDurableReservationDoesNotRunInline(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: "test-user", Mode: session.ModeGeneral}
	s := New(chat, "m").WithPlatformAccess(&service.PlatformAccess{}).
		WithChatRuntime(func(context.Context, string, string) error { return nil })
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s/send-message", strings.NewReader(`{"query":"hello"}`))
	w := httptest.NewRecorder()
	s.AuthenticatedHandler(testPrincipal).ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || len(chat.turns) != 0 {
		t.Fatalf("non-durable queue ran inline: %d %s", w.Code, w.Body)
	}
}
