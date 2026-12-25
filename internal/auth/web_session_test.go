package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestWebSessionSurvivesAcrossAuthInstances(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	first := New(st.Users(), st.Roles())
	if err := first.Bootstrap(ctx, "admin-pw"); err != nil {
		t.Fatal(err)
	}
	session, err := first.Login(ctx, DefaultAdminUsername, "admin-pw")
	if err != nil {
		t.Fatal(err)
	}
	sessions, ok := st.Users().(interface{ WebSessions() store.WebSessionStore })
	if !ok {
		t.Fatal("store users do not expose persistent web sessions")
	}
	if _, err := sessions.WebSessions().GetWebSession(ctx, session.Token); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("plaintext token stored as index key: %v", err)
	}
	if _, err := sessions.WebSessions().GetWebSession(ctx, TokenHash(session.Token)); err != nil {
		t.Fatalf("token hash not persisted: %v", err)
	}

	second := New(st.Users(), st.Roles())
	user, role, err := second.RecheckToken(ctx, session.Token)
	if err != nil || user == nil || role == nil || user.Username != DefaultAdminUsername {
		t.Fatalf("second instance recheck=%v %v err=%v", user, role, err)
	}
	user, role, err = second.RecheckSessionHash(ctx, TokenHash(session.Token))
	if err != nil || user == nil || role == nil || user.ID != session.UserID {
		t.Fatalf("hash recheck=%v %v err=%v", user, role, err)
	}
	if _, _, err := second.RecheckSessionHash(ctx, session.Token); err == nil {
		t.Fatal("plaintext token accepted as session hash")
	}
	if err := second.Logout(session.Token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := first.UserByToken(ctx, session.Token); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("logged out session still valid on first instance: %v", err)
	}

	relogin, err := first.Login(ctx, DefaultAdminUsername, "admin-pw")
	if err != nil {
		t.Fatal(err)
	}
	second.revokeUser(relogin.UserID)
	if _, _, err := first.UserByToken(ctx, relogin.Token); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("revoked user session still valid: %v", err)
	}
	if _, err := sessions.WebSessions().GetWebSession(ctx, TokenHash(relogin.Token)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked session row survived: %v", err)
	}
}
