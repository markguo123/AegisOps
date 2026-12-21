package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestDiagnosticMemoryDraftRejectsGeneralSessionSource(t *testing.T) {
	f := newReportFixture(t, nil)
	memories := service.NewDiagnosticMemories(f.st, f.authzSvc)
	f.server.WithDiagnosticMemories(memories)
	ctx := context.Background()
	if err := f.st.Settings().Set(ctx, &store.Settings{Group: "memory", Key: "enabled", Value: "true"}); err != nil {
		t.Fatal(err)
	}
	users, err := f.st.Users().List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var owner string
	for _, user := range users {
		if user.Username == "admin" {
			owner = user.ID
		}
	}
	if owner == "" {
		t.Fatal("fixture admin not found")
	}
	source := &session.Session{ID: "general-memory-source", UserID: owner, Mode: session.ModeGeneral}
	if err := f.st.Sessions().Create(ctx, source); err != nil {
		t.Fatal(err)
	}
	turn := &session.Turn{
		ID: "general-memory-turn", SessionID: source.ID, UserID: owner,
		Status: session.TurnDone, Input: "q", Output: "a",
	}
	if err := f.st.Turns().Create(ctx, turn); err != nil {
		t.Fatal(err)
	}
	body := `{"sourceSessionId":"` + source.ID + `","sourceTurnId":"` + turn.ID + `"}`
	if status, _, raw := f.req(t, http.MethodPost, "/api/v1/me/memories/draft", f.adminToken(t), body); status != http.StatusNotFound {
		t.Fatalf("general source draft status=%d body=%s", status, raw)
	}
}
