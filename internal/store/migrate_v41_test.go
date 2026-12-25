package store

import (
	"context"
	"testing"
)

func TestMigrateLegacyPodDispatchPreservesHistory(t *testing.T) {
	testMigrateLegacyPodDispatch(t, newTestStore(t).(*dbStore))
}

func TestMigrateLegacyPodDispatchPreservesHistoryMySQL(t *testing.T) {
	db := openMySQLIsolated(t).(*dbStore)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testMigrateLegacyPodDispatch(t, db)
}

func testMigrateLegacyPodDispatch(t *testing.T, db *dbStore) {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"queued", "running", "finished", "current"} {
		createV19Execution(t, db, id, "cluster_tool")
	}
	execV19TestSQL(t, db, "UPDATE executions SET tool_name='exec_pod' WHERE execution_id<>?", "current")
	execV19TestSQL(t, db, "UPDATE executions SET status='running' WHERE execution_id='running'")
	execV19TestSQL(t, db, "UPDATE executions SET status='succeeded' WHERE execution_id='finished'")
	for range 2 {
		tx, err := db.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migrateLegacyPodDispatch(ctx, tx, db.dialect); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]string{"queued": "canceled", "running": "needs_review", "finished": "succeeded", "current": "approved"} {
		var got string
		err := db.db.QueryRowContext(ctx, "SELECT status FROM executions WHERE execution_id=?", id).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("%s: got %q, want %q, err=%v", id, got, want, err)
		}
	}
}
