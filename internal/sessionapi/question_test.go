package sessionapi

import (
	"github.com/k8s-ai/k8s-ai/internal/session"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRetiredQuestionWaiterRejectsOldAnswers(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: "u-owner"}
	h := New(chat, "m").AuthenticatedHandler(ownershipResolver(map[string]string{"token": "owner", "other": "other"}, nil))
	for _, tc := range []struct {
		method, token string
		want          int
	}{{"GET", "token", 200}, {"POST", "token", 409}, {"POST", "other", 404}} {
		r := httptest.NewRequest(tc.method, "/api/v1/sessions/s/question", strings.NewReader(`{"id":"old-question","sessionId":"s","turnId":"t","status":"skipped"}`))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s: %d %s", tc.method, w.Code, w.Body)
		}
	}
}
