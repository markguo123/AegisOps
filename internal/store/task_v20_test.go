package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func mustV20(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestV20Migration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migration.db")
	ledger, err := OpenSQLite(path)
	mustV20(t, err)
	db := ledger.(*dbStore)
	defer db.db.Close()
	mustV20(t, db.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)"); err != nil {
			return err
		}
		for _, migration := range migrations {
			if migration.version > 19 {
				break
			}
			if err := migration.up(ctx, tx, db.dialect); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version,name) VALUES (?,?)", migration.version, migration.name); err != nil {
				return err
			}
		}
		return nil
	}))
	if _, err := db.db.ExecContext(ctx, `INSERT INTO executions (execution_id,session_id,tool_call_id,approval_id,actor_id,executor_type,tool_name,tool_version,arguments,target,identity_ref,output_policy,content_refs,credential_version,spec_digest,status,created_at,updated_at) VALUES ('previous','session','previous','','','sandbox','','','{}','{}','{}','{}','[]','','digest','approved',?,?)`, time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	mustV20(t, db.Migrate(ctx))
	mustV20(t, db.Migrate(ctx))
	readback, err := sql.Open("sqlite", path)
	mustV20(t, err)
	defer readback.Close()
	var status string
	mustV20(t, readback.QueryRow("SELECT status FROM executions WHERE execution_id='previous'").Scan(&status))
	if status != "approved" {
		t.Fatal(status)
	}
	var version int
	mustV20(t, readback.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&version))
	if version != schemaVersion {
		t.Fatal(version)
	}
	for _, name := range []string{"tasks", "task_targets", "task_runs", "run_checkpoints", "task_comments", "task_reviews", "task_shares", "task_approvals"} {
		var found string
		mustV20(t, readback.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&found))
	}
	for _, idx := range schemaV20Indexes {
		var table string
		mustV20(t, readback.QueryRow("SELECT tbl_name FROM sqlite_master WHERE type='index' AND name=?", idx.name).Scan(&table))
		if table != idx.table {
			t.Fatalf("%s on %s", idx.name, table)
		}
	}
}

func taskSpecV20() TaskSpec {
	return TaskSpec{TaskID: "task", OwnerID: "owner", Status: "pending", CompletionCriteria: "[]", Scope: "{}", Targets: []TaskTarget{{TargetType: "cluster", TargetID: "cluster"}}}
}
func runSpecV20(id string) RunSpec {
	return RunSpec{RunID: id, TaskID: "task", Status: "pending", Input: "{}", Skills: "[]"}
}

func TestV20ActiveRunCAS(t *testing.T) {
	runV20ActiveRunCAS(t, chatStoreOf(t).(*dbStore))
}

func TestV20RunClaimAndFinish(t *testing.T) {
	runV20RunClaimAndFinish(t, chatStoreOf(t).(*dbStore))
}

func TestV20CheckpointRetention(t *testing.T) {
	runV20CheckpointRetention(t, chatStoreOf(t).(*dbStore))
}

func TestV20InvalidStatuses(t *testing.T) {
	runV20InvalidStatuses(t, chatStoreOf(t).(*dbStore))
}