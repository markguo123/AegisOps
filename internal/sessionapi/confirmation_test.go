package sessionapi

import (
	"context"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApprovalAuditFailureAllowsRetry(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: "u-owner"}
	s := New(chat, "m")
	failing := true
	calls := 0
	s.WithAudit(func(context.Context, store.AuditEvent) error {
		if failing {
			return errors.New("audit unavailable")
		}
		return nil
	})
	s.WithRuntimeApprovals(func(context.Context, string, string, string, string, uint64) error { calls++; return nil })
	h := s.AuthenticatedHandler(ownershipResolver(map[string]string{"token": "owner"}, nil))
	for _, want := range []int{503, 200} {
		r := httptest.NewRequest("POST", "/api/v1/sessions/s/approve", strings.NewReader(`{"choice":"yes","approvalId":"approval-test"}`))
		r.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%d want %d: %s", w.Code, want, w.Body)
		}
		if failing && calls != 0 {
			t.Fatal("decision submitted before audit")
		}
		failing = false
	}
	if calls != 1 {
		t.Fatalf("decision calls=%d", calls)
	}
}
func TestRetiredInlineApprovalCannotWakeLocalExecution(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: "u-owner"}
	s := New(chat, "m")
	calls := 0
	s.WithAudit(func(context.Context, store.AuditEvent) error { return nil })
	s.WithRuntimeApprovals(func(context.Context, string, string, string, string, uint64) error {
		calls++
		return store.ErrApprovalConflict
	})
	h := s.AuthenticatedHandler(ownershipResolver(map[string]string{"token": "owner"}, nil))
	for _, id := range []string{"", "old-inline-ticket", "approval-expired", "approval-consumed"} {
		r := httptest.NewRequest("POST", "/api/v1/sessions/s/approve", strings.NewReader(`{"choice":"yes","approvalId":"`+id+`"}`))
		r.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 409 {
			t.Fatalf("%s: %d", id, w.Code)
		}
	}
	if calls != 2 || len(chat.turns) != 0 {
		t.Fatalf("calls=%d turns=%d", calls, len(chat.turns))
	}
}
func TestApprovalCommitConflictDoesNotAuditSuccess(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: "u-owner"}
	s := New(chat, "m")
	var events []store.AuditEvent
	s.WithAudit(func(_ context.Context, e store.AuditEvent) error { events = append(events, e); return nil })
	s.WithRuntimeApprovals(func(context.Context, string, string, string, string, uint64) error { return store.ErrApprovalConflict })
	r := httptest.NewRequest("POST", "/api/v1/sessions/s/approve", strings.NewReader(`{"choice":"yes","approvalId":"approval-test"}`))
	r.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	s.AuthenticatedHandler(ownershipResolver(map[string]string{"token": "owner"}, nil)).ServeHTTP(w, r)
	if w.Code != 409 || len(events) != 1 || events[0].Action != "approval.answer.attempt" || events[0].Status != "pending" {
		t.Fatalf("%d %+v", w.Code, events)
	}
}

func TestRuntimeApprovalRequiresSessionOwner(t *testing.T) {
	chat := newFakeChat()
	chat.sessions["s"] = &session.Session{ID: "s", UserID: "u-owner", Cluster: "c", Coverage: []byte(`{"version":1,"clusterId":"c","targets":[{"clusterId":"c","actions":["read"]}]}`)}
	server := New(chat, "model").WithPlatformAccess(&service.PlatformAccess{})
	server.WithAudit(func(context.Context, store.AuditEvent) error { return nil })
	calls := 0
	server.WithRuntimeApprovals(func(_ context.Context, sessionID, actorID, approvalID, choice string, revision uint64) error {
		calls++
		if sessionID != "s" || actorID != "u-owner" || approvalID != "approval-run" || choice != "yes" || revision != 4 {
			t.Fatalf("unexpected decision: %q %q %q %q %d", sessionID, actorID, approvalID, choice, revision)
		}
		return nil
	})
	handler := server.AuthenticatedHandler(ownershipResolver(map[string]string{"owner-token": "owner", "other-token": "other"}, nil))
	for _, tc := range []struct {
		token         string
		status, calls int
	}{{"other-token", 404, 0}, {"owner-token", 200, 1}} {
		r := httptest.NewRequest("POST", "/api/v1/sessions/s/approve", strings.NewReader(`{"choice":"yes","approvalId":"approval-run","expectedRevision":4}`))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.status || calls != tc.calls {
			t.Fatalf("%s: status=%d calls=%d body=%s", tc.token, w.Code, calls, w.Body.String())
		}
	}
}
