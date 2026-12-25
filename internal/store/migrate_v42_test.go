package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestMigrateLegacyPodRequests(t *testing.T) {
	testMigrateLegacyPodRequests(t, newTestStore(t).(*dbStore))
}

func TestMigrateLegacyPodRequestsMySQL(t *testing.T) {
	db := openMySQLIsolated(t).(*dbStore)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testMigrateLegacyPodRequests(t, db)
}

func testMigrateLegacyPodRequests(t *testing.T, db *dbStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	for _, request := range []AccessRequest{
		{ID: "legacy", Version: 1, Status: RequestPendingReview, Input: AccessRequestInput{Capabilities: []string{"exec"}}, Actions: []string{"read", "operate", "exec"}},
		{ID: "history", Version: 1, Status: RequestApproved, Input: AccessRequestInput{Capabilities: []string{"exec"}}},
		{ID: "current", Version: 1, Status: RequestPendingReview, Input: AccessRequestInput{Capabilities: []string{"operate"}, Reason: "exec mentioned in prose"}},
	} {
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		execV19TestSQL(t, db, `INSERT INTO access_requests
			(id,applicant_id,key_hash,fingerprint,cluster_id,status,version,data,created_at,updated_at)
			VALUES(?,'owner',?,'digest','cluster',?,?,?,?,?)`, request.ID, request.ID, request.Status, request.Version, string(data), now, now)
	}
	for range 2 {
		execV19TestSQL(t, db, "DELETE FROM schema_migrations WHERE version=42")
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]string{"legacy": RequestRejected, "history": RequestApproved, "current": RequestPendingReview} {
		var status string
		if err := db.db.QueryRowContext(ctx, "SELECT status FROM access_requests WHERE id=?", id).Scan(&status); err != nil || status != want {
			t.Fatalf("%s: got %q want %q err=%v", id, status, want, err)
		}
	}
	for _, table := range []string{"access_request_events", "access_notifications"} {
		var count int
		err := db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE request_id='legacy'").Scan(&count)
		if err != nil || count != 1 {
			t.Fatalf("%s: got %d err=%v", table, count, err)
		}
	}
}
