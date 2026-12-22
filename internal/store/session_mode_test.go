package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

func TestLegacySessionModeMigration(t *testing.T) {
	testLegacySessionModeMigration(t, newTestStore(t))
}

func TestLegacySessionModeMigrationMySQL(t *testing.T) {
	st := openMySQLIsolated(t)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testLegacySessionModeMigration(t, st)
}

func testLegacySessionModeMigration(t *testing.T, backend Store) {
	t.Helper()
	st := backend.(*dbStore)
	ctx := context.Background()
	for _, name := range []string{"bound", "unbound", "damaged", "ownerless"} {
		s := &session.Session{ID: name, UserID: "u", Cluster: "c", Coverage: json.RawMessage(`{"version":1,"clusterId":"c","targets":[{"clusterId":"c","actions":["read"]}]}`)}
		s.AddMessage(session.Message{Role: "user", Content: "keep original"})
		switch name {
		case "unbound":
			s.Cluster = ""
		case "damaged":
			s.Coverage = json.RawMessage(`{"version":99}`)
		case "ownerless":
			s.UserID = ""
		}
		if err := st.Sessions().Create(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		tx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migrateLegacySessionModes(ctx, tx, nil); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.Sessions().List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		full, err := st.Sessions().Get(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := session.Mode("")
		if row.ID == "bound" {
			want = session.ModeCluster
		}
		if row.Mode != want || full.Mode != want || full.Messages[0].Content != "keep original" {
			t.Fatalf("migration changed boundary or message: %+v", full)
		}
	}
}

func TestSessionModeIndexMatchesDetail(t *testing.T) {
	testSessionModeIndexMatchesDetail(t, newTestStore(t))
}

func TestSessionModeIndexMatchesDetailMySQL(t *testing.T) {
	st := openMySQLIsolated(t)
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	testSessionModeIndexMatchesDetail(t, st)
}

func testSessionModeIndexMatchesDetail(t *testing.T, st Store) {
	t.Helper()
	ctx := context.Background()
	for _, mode := range []session.Mode{"", session.ModeGeneral, session.ModeCluster} {
		id := "mode-" + string(mode)
		s := &session.Session{ID: id, UserID: "u", Mode: mode}
		if err := st.Sessions().Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		full, err := st.Sessions().Get(ctx, id)
		if err != nil || full.Mode != mode {
			t.Fatalf("detail: %+v, %v", full, err)
		}
		full.Name = "renamed"
		if err := st.Sessions().Update(ctx, full); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.Sessions().List(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("list: %+v, %v", rows, err)
	}
	for _, row := range rows {
		if row.ID != "mode-"+string(row.Mode) || row.Name != "renamed" || len(row.Messages) != 0 {
			t.Fatalf("index differs from detail: %+v", row)
		}
	}
}
