package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func runAccessCatalog(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	for _, role := range []string{"admin", "user"} {
		if err := s.Roles().Create(ctx, &Role{ID: "catalog-" + role, Name: role}); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"admin", "user"} {
		if err := s.Users().Create(ctx, &User{ID: "catalog-" + role, Username: "catalog-" + role, RoleID: "catalog-" + role, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	const target = "internal-private-target"
	if err := s.Clusters().Create(ctx, &Cluster{ID: target, Name: "private-cluster", Server: "https://private.example", Context: "private-context"}); err != nil {
		t.Fatal(err)
	}
	catalog := s.AccessCatalog()
	items, err := catalog.List(ctx, "", 0, 20)
	if err != nil || len(items) != 0 {
		t.Fatalf("default must be hidden: %v %v", items, err)
	}
	c, err := catalog.Get(ctx, target)
	if err != nil || c.Enabled || c.Version != 0 {
		t.Fatalf("default config: %+v %v", c, err)
	}
	c.Enabled = true
	c.Name = "Public 100%_entry"
	c.Environment = "testing"
	if _, err = catalog.Put(ctx, target, "catalog-user", 0, c); !errors.Is(err, ErrCatalogForbidden) {
		t.Fatalf("nonadmin: %v", err)
	}
	c, err = catalog.Put(ctx, target, "catalog-admin", 0, c)
	if err != nil {
		t.Fatal(err)
	}
	if c.Version != 1 || len(c.EntryID) != 32 || strings.Contains(c.EntryID, target) {
		t.Fatalf("bad identity: %+v", c)
	}
	items, err = catalog.List(ctx, "%_", 0, 20)
	if err != nil || len(items) != 1 {
		t.Fatalf("literal search: %v %v", items, err)
	}
	b, _ := json.Marshal(items)
	for _, secret := range []string{target, "clusterId", "private.example", "private-context", "private-cluster"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("public leak: %s", b)
		}
	}
	if _, err = catalog.Put(ctx, target, "catalog-admin", 0, c); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("stale create: %v", err)
	}
	c.Enabled = false
	disabled, err := catalog.Put(ctx, target, "catalog-admin", 1, c)
	if err != nil || disabled.Version != 2 || disabled.EntryID != c.EntryID {
		t.Fatalf("disable: %+v %v", disabled, err)
	}
	if _, err = catalog.Put(ctx, target, "catalog-admin", 1, c); !errors.Is(err, ErrConcurrentUpdate) {
		t.Fatalf("stale edit: %v", err)
	}
	items, err = catalog.List(ctx, "", 0, 20)
	if err != nil || len(items) != 0 {
		t.Fatalf("hidden: %v %v", items, err)
	}
	if err = s.Clusters().Delete(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err = s.Clusters().Create(ctx, &Cluster{ID: target, Name: "private-cluster"}); err != nil {
		t.Fatal(err)
	}
	c, err = catalog.Get(ctx, target)
	if err != nil || c.Version != 0 || c.Enabled {
		t.Fatalf("recreated target inherited catalog: %+v %v", c, err)
	}
}

func TestAccessCatalogSQLite(t *testing.T) { runAccessCatalog(t, newTestStore(t)) }
func TestAccessCatalogMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runAccessCatalog(t, s)
}

func TestAccessCatalogAuditRollback(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.Roles().Create(ctx, &Role{ID: "admin", Name: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Users().Create(ctx, &User{ID: "a", Username: "a", RoleID: "admin", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Clusters().Create(ctx, &Cluster{ID: "c", Name: "c"}); err != nil {
		t.Fatal(err)
	}
	db := s.(*dbStore).db
	if _, err := db.Exec(`CREATE TRIGGER fail_catalog_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AccessCatalog().Put(ctx, "c", "a", 0, CatalogConfiguration{Enabled: true, PublicCatalogEntry: PublicCatalogEntry{Name: "public"}}); err == nil {
		t.Fatal("accepted without audit")
	}
	c, err := s.AccessCatalog().Get(ctx, "c")
	if err != nil || c.Version != 0 {
		t.Fatalf("configuration not rolled back: %+v %v", c, err)
	}
}
