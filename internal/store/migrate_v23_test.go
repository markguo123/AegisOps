package store

import (
	"context"
	"testing"
	"time"
)

func TestV23Authz(t *testing.T) {
	runV23Authz(t, chatStoreOf(t).(*dbStore))
}

func runV23Authz(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	ctx := context.Background()
	// Restore the Schema 22 shape on this test database before inserting a legacy row.
	execV19TestSQL(t, db, "DELETE FROM schema_migrations WHERE version=23")
	execV19TestSQL(t, db, "ALTER TABLE authz_grants DROP COLUMN target_type")
	execV19TestSQL(t, db, "ALTER TABLE authz_grants DROP COLUMN host_id")
	now := time.Now().UTC()
	execV19TestSQL(t, db, `INSERT INTO authz_grants
 (id, principal_type, principal_id, cluster_id, scope_type, resource_profile, namespaces, permissions, created_at, updated_at)
 VALUES ('legacy-v23', 'user', 'user-v23', 'cluster-v23', 'namespace', 'builtin_namespaced', '["default"]', '["read"]', ?, ?)`, now, now)
	mustV20(t, db.Migrate(ctx))

	// Simulate a retry after the columns exist but before the migration record is written.
	execV19TestSQL(t, db, "DELETE FROM schema_migrations WHERE version=23")
	mustV20(t, db.Migrate(ctx))
	var targetType, hostID string
	mustV20(t, db.db.QueryRowContext(ctx, "SELECT target_type, host_id FROM authz_grants WHERE id='legacy-v23'").Scan(&targetType, &hostID))
	if targetType != GrantTargetCluster || hostID != "" {
		t.Fatalf("legacy target type=%q host=%q", targetType, hostID)
	}
	grants := db.AuthzGrants()
	legacy, err := grants.Get(ctx, "legacy-v23")
	mustV20(t, err)
	if legacy.TargetType != GrantTargetCluster || legacy.HostID != "" || legacy.ScopeType != "namespace" || legacy.Namespaces != `["default"]` || legacy.Permissions != `["read"]` {
		t.Fatalf("legacy grant changed: %+v", legacy)
	}
	host := &AuthzGrant{
		ID: "host-v23", PrincipalType: "user", PrincipalID: "user-v23",
		TargetType: GrantTargetHost, HostID: "host-1", Namespaces: "[]", Permissions: `["read","execute"]`,
	}
	mustV20(t, grants.Create(ctx, host))
	got, err := grants.Get(ctx, host.ID)
	mustV20(t, err)
	if got.TargetType != host.TargetType || got.HostID != host.HostID || got.Permissions != host.Permissions || got.Namespaces != "[]" {
		t.Fatalf("host grant round trip: %+v", got)
	}
	host.HostID = ""
	host.ClusterID = "cluster-v23"
	mustV20(t, grants.Update(ctx, host))
	for _, list := range []func() ([]*AuthzGrant, error){
		func() ([]*AuthzGrant, error) { return grants.List(ctx) },
		func() ([]*AuthzGrant, error) { return grants.ListByPrincipal(ctx, "user", "user-v23") },
	} {
		rows, err := list()
		mustV20(t, err)
		found := false
		for _, g := range rows {
			if g.ID == host.ID {
				found = true
				if g.TargetType != GrantTargetHost || g.HostID != "" || g.ClusterID != host.ClusterID {
					t.Fatalf("updated host grant: %+v", g)
				}
			}
		}
		if !found {
			t.Fatal("updated host grant missing from list")
		}
	}
	mustV20(t, grants.Delete(ctx, host.ID))
	mustV20(t, grants.Delete(ctx, legacy.ID))
}
