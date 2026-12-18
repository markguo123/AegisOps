package store

import (
	"context"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

func TestSessionModeIndexMatchesDetail(t *testing.T) {
	st := newTestStore(t)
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
