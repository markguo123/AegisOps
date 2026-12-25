package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWebSessionPersistence(t *testing.T) {
	runWebSessionPersistence(t, newTestStore(t).(*dbStore))
}
func TestWebSessionPersistenceMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runWebSessionPersistence(t, db.(*dbStore))
}

func runWebSessionPersistence(t *testing.T, db *dbStore) {
	ctx := context.Background()
	now := time.Now().UTC()
	session := WebSession{TokenHash: "hash-1", UserID: "user-1", Source: "local", SessionVersion: 2, CreatedAt: now, LastActiveAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := db.CreateWebSession(ctx, WebSession{TokenHash: "", UserID: "user-1", ExpiresAt: now.Add(time.Hour)}); err == nil {
		t.Fatal("invalid web session accepted")
	}
	if err := db.CreateWebSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateWebSession(ctx, session); err == nil {
		t.Fatal("duplicate token hash accepted")
	}
	got, err := db.GetWebSession(ctx, "hash-1")
	if err != nil || got.UserID != "user-1" || got.Source != "local" || got.SessionVersion != 2 {
		t.Fatalf("get web session=%+v err=%v", got, err)
	}
	if _, err := db.GetWebSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing web session err=%v", err)
	}
	touched := now.Add(time.Minute)
	if err := db.TouchWebSession(ctx, "hash-1", touched); err != nil {
		t.Fatal(err)
	}
	if err := db.TouchWebSession(ctx, "missing", touched); !errors.Is(err, ErrNotFound) {
		t.Fatalf("touch missing err=%v", err)
	}
	if err := db.CreateWebSession(ctx, WebSession{TokenHash: "hash-2", UserID: "user-1", Source: "oidc", CreatedAt: now, LastActiveAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateWebSession(ctx, WebSession{TokenHash: "hash-3", UserID: "user-2", Source: "local", CreatedAt: now, LastActiveAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteWebSessionsBySource(ctx, "oidc"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetWebSession(ctx, "hash-2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("oidc session survived source cleanup: %v", err)
	}
	if err := db.DeleteWebSessionsByUser(ctx, "user-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetWebSession(ctx, "hash-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("user session survived user cleanup: %v", err)
	}
	if err := db.DeleteWebSession(ctx, "hash-3"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetWebSession(ctx, "hash-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session survived: %v", err)
	}
}
