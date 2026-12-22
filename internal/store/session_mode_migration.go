package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

func migrateLegacySessionModes(ctx context.Context, tx *sql.Tx, _ dialect) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, user_id, cluster_id, data FROM sessions WHERE mode = ''`)
	if err != nil {
		return err
	}
	type patch struct{ id, data string }
	var patches []patch
	for rows.Next() {
		var id, owner, cluster, data string
		if err := rows.Scan(&id, &owner, &cluster, &data); err != nil {
			rows.Close()
			return err
		}
		var s session.Session
		if json.Unmarshal([]byte(data), &s) != nil || s.ID != id || s.UserID != owner || s.Cluster != cluster || s.Mode != "" {
			continue
		}
		mode, err := s.PlatformMode()
		if err != nil || mode != session.ModeCluster {
			continue
		}
		// Preserve unknown fields and all original message values during upgrade.
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(data), &object) != nil {
			continue
		}
		object["mode"], _ = json.Marshal(mode)
		encoded, err := json.Marshal(object)
		if err != nil {
			rows.Close()
			return err
		}
		patches = append(patches, patch{id, string(encoded)})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, p := range patches {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET mode=?, data=?, data_size=? WHERE id=? AND mode=''`, session.ModeCluster, p.data, len(p.data), p.id); err != nil {
			return err
		}
	}
	return nil
}
