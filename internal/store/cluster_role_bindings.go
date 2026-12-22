package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var ErrInvalidClusterRoleBinding = errors.New("store: invalid cluster role binding")

type ClusterRoleBinding struct {
	ID         string            `json:"id"`
	ClusterID  string            `json:"clusterId"`
	ExpiresAt  *time.Time        `json:"expiresAt"`
	CreatedBy  string            `json:"createdBy"`
	Delegation *DelegationPolicy `json:"delegationPolicy,omitempty"`
	Reason     string            `json:"reason"`
}

type ClusterRoleBindingStore interface {
	List(context.Context, string) ([]ClusterRoleBinding, error)
	Put(context.Context, string, string, int64, []ClusterRoleBinding, []string) error
	Revision(context.Context, string) (int64, error)
}

type clusterRoleBindingStore struct{ s *dbStore }

func (s *dbStore) ClusterRoleBindings() ClusterRoleBindingStore {
	return &clusterRoleBindingStore{s: s}
}

func migrateClusterRoleBindings(ctx context.Context, tx *sql.Tx, d dialect) error {
	if _, err := tx.ExecContext(ctx, d.addColumn("users", column{name: "binding_revision", kind: colInt, def: "0"})); err != nil && !d.isDuplicateColumnErr(err) {
		return err
	}
	tables := []tableSpec{
		{name: "cluster_role_bindings", primaryKey: []string{"user_id", "cluster_id"}, cols: []column{
			{name: "user_id", kind: colText}, {name: "cluster_id", kind: colText},
			{name: "binding_id", kind: colText, unique: true}, {name: "expires_at", kind: colTimeOrNull},
			{name: "created_by", kind: colText}, {name: "reason", kind: colLong},
		}},
	}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return err
		}
	}
	return nil
}

func (st *clusterRoleBindingStore) List(ctx context.Context, userID string) ([]ClusterRoleBinding, error) {
	rows, err := st.s.db.QueryContext(ctx, `SELECT b.binding_id,b.cluster_id,b.expires_at,b.created_by,b.reason,COALESCE(b.delegation_policy,'null')
  FROM cluster_role_bindings b JOIN clusters c ON c.id=b.cluster_id
  WHERE b.user_id=? ORDER BY b.cluster_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClusterRoleBinding{}
	for rows.Next() {
		var b ClusterRoleBinding
		var expiry sql.NullTime
		var policy string
		if err := rows.Scan(&b.ID, &b.ClusterID, &expiry, &b.CreatedBy, &b.Reason, &policy); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(policy), &b.Delegation); err != nil {
			return nil, err
		}
		if expiry.Valid {
			b.ExpiresAt = &expiry.Time
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Put replaces the named bindings and removes only the supplied binding identities.
func (st *clusterRoleBindingStore) Put(ctx context.Context, userID, actorID string, revision int64, replacements []ClusterRoleBinding, removeIDs []string) error {
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = putBindings(ctx, tx, userID, actorID, revision, replacements, removeIDs); err != nil {
		return err
	}
	return tx.Commit()
}
func putBindings(ctx context.Context, tx *sql.Tx, userID, actorID string, revision int64, replacements []ClusterRoleBinding, removeIDs []string) error {
	var role, status string
	if err := tx.QueryRowContext(ctx, `SELECT r.name,u.status FROM users u JOIN roles r ON r.id=u.role_id WHERE u.id=?`, actorID).Scan(&role, &status); err != nil {
		return mapErr(err, "read binding actor")
	}
	if role != "admin" || status != "active" {
		return ErrInvalidClusterRoleBinding
	}
	if err := tx.QueryRowContext(ctx, `SELECT r.name,u.status FROM users u JOIN roles r ON r.id=u.role_id WHERE u.id=?`, userID).Scan(&role, &status); err != nil {
		return mapErr(err, "read binding subject")
	}
	if role != "user" || status != "active" {
		return ErrInvalidClusterRoleBinding
	}
	res, err := tx.ExecContext(ctx, "UPDATE users SET binding_revision=binding_revision+1 WHERE id=? AND binding_revision=?", userID, revision)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil {
		return e
	} else if n != 1 {
		return ErrConcurrentUpdate
	}
	for _, id := range removeIDs {
		if err := revokeDelegations(ctx, tx, "parent_binding_id=?", id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM cluster_role_bindings WHERE user_id=? AND binding_id=?", userID, id)
		if err != nil {
			return err
		}
		if err = ensureAffected(res, "remove binding"); err != nil {
			return err
		}
	}
	for _, b := range replacements {
		var cluster string
		if err = tx.QueryRowContext(ctx, "SELECT id FROM clusters WHERE id=?", b.ClusterID).Scan(&cluster); err != nil {
			return mapErr(err, "read binding cluster")
		}
		if err = revokeDelegations(ctx, tx, "parent_binding_id IN (SELECT binding_id FROM cluster_role_bindings WHERE user_id=? AND cluster_id=?)", userID, b.ClusterID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM cluster_role_bindings WHERE user_id=? AND cluster_id=?", userID, b.ClusterID); err != nil {
			return err
		}
		policy, err := json.Marshal(b.Delegation)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO cluster_role_bindings(user_id,cluster_id,binding_id,expires_at,created_by,reason,delegation_policy) VALUES(?,?,?,?,?,?,?)`,
			userID, b.ClusterID, b.ID, b.ExpiresAt, actorID, b.Reason, string(policy)); err != nil {
			return err
		}
	}
	return nil
}

func (st *clusterRoleBindingStore) Revision(ctx context.Context, userID string) (int64, error) {
	var revision int64
	err := st.s.db.QueryRowContext(ctx, "SELECT binding_revision FROM users WHERE id=?", userID).Scan(&revision)
	return revision, mapErr(err, "read binding revision")
}
