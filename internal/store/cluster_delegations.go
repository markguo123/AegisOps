package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

var ErrDelegationDenied = errors.New("store: delegation outside current binding")

type DelegationPolicy struct {
	Namespaces []string `json:"namespaces"`
	Actions    []string `json:"actions"`
	MaxDays    int      `json:"maxDays"`
}

type ClusterDelegation struct {
	ID              string     `json:"id"`
	ParentBindingID string     `json:"parentBindingId"`
	UserID          string     `json:"userId"`
	ClusterID       string     `json:"clusterId"`
	IssuedBy        string     `json:"issuedBy"`
	Namespaces      []string   `json:"namespaces"`
	Actions         []string   `json:"actions"`
	ExpiresAt       time.Time  `json:"expiresAt"`
	RevokedAt       *time.Time `json:"revokedAt,omitempty"`
	Reason          string     `json:"reason"`
}

type ClusterDelegationStore interface {
	Create(context.Context, ClusterDelegation) error
	ListIssued(context.Context, string, string) ([]ClusterDelegation, error)
	Revoke(context.Context, string, string, string) error
	Effective(context.Context, string, string, time.Time) ([]ClusterDelegation, error)
}

type clusterDelegationStore struct{ s *dbStore }

func (s *dbStore) ClusterDelegations() ClusterDelegationStore { return &clusterDelegationStore{s: s} }

func migrateClusterDelegations(ctx context.Context, tx *sql.Tx, d dialect) error {
	if _, err := tx.ExecContext(ctx, d.addColumn("cluster_role_bindings", column{name: "delegation_policy", kind: colLong, nullable: true})); err != nil && !d.isDuplicateColumnErr(err) {
		return err
	}
	table := tableSpec{name: "cluster_delegations", cols: []column{
		{name: "id", kind: colText, primary: true}, {name: "parent_binding_id", kind: colText}, {name: "user_id", kind: colText},
		{name: "cluster_id", kind: colText}, {name: "issued_by", kind: colText}, {name: "namespaces", kind: colLong},
		{name: "actions", kind: colLong}, {name: "expires_at", kind: colTime}, {name: "revoked_at", kind: colTimeOrNull}, {name: "reason", kind: colLong},
	}}
	if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
		return err
	}
	for _, idx := range []indexSpec{{name: "idx_delegations_subject", table: table.name, cols: "user_id,cluster_id"}, {name: "idx_delegations_parent", table: table.name, cols: "parent_binding_id"}} {
		if _, err := tx.ExecContext(ctx, d.createIndex(idx.name, idx.table, idx.cols)); err != nil && !d.isDuplicateIndexErr(err) {
			return err
		}
	}
	return nil
}

func (st *clusterDelegationStore) Create(ctx context.Context, g ClusterDelegation) error {
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := createClusterDelegationTx(ctx, tx, g); err != nil {
		return err
	}
	return tx.Commit()
}

// createClusterDelegationTx is shared by direct delegation and request approval.
// Callers hold the security lock and a serializable database transaction.
func createClusterDelegationTx(ctx context.Context, tx *sql.Tx, g ClusterDelegation) error {
	now := time.Now().UTC()
	var expiry sql.NullTime
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT b.expires_at,COALESCE(b.delegation_policy,'null') FROM cluster_role_bindings b JOIN users u ON u.id=b.user_id
 JOIN roles r ON r.id=u.role_id JOIN clusters c ON c.id=b.cluster_id
 WHERE b.binding_id=? AND b.user_id=? AND b.cluster_id=? AND u.status='active' AND r.name='user'`, g.ParentBindingID, g.IssuedBy, g.ClusterID).Scan(&expiry, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDelegationDenied
	}
	if err != nil {
		return err
	}
	var policy *DelegationPolicy
	if err = json.Unmarshal([]byte(raw), &policy); err != nil {
		return err
	}
	if policy == nil || g.UserID == g.IssuedBy || !g.ExpiresAt.After(now) || g.ExpiresAt.After(now.AddDate(0, 0, policy.MaxDays)) ||
		(expiry.Valid && (!expiry.Time.After(now) || g.ExpiresAt.After(expiry.Time))) ||
		!policyContains(policy, g) {
		return ErrDelegationDenied
	}
	var eligible int
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN roles r ON r.id=u.role_id
 WHERE u.id=? AND u.status='active' AND u.builtin_slot IS NULL AND r.name='user'
 AND NOT EXISTS (SELECT 1 FROM cluster_role_bindings b WHERE b.user_id=u.id AND b.cluster_id=?
 AND (b.expires_at IS NULL OR b.expires_at>?))`, g.UserID, g.ClusterID, now).Scan(&eligible)
	if err != nil {
		return err
	}
	if eligible != 1 {
		return ErrDelegationDenied
	}
	ns, _ := json.Marshal(g.Namespaces)
	actions, _ := json.Marshal(g.Actions)
	if _, err = tx.ExecContext(ctx, `INSERT INTO cluster_delegations(id,parent_binding_id,user_id,cluster_id,issued_by,namespaces,actions,expires_at,reason)
 VALUES(?,?,?,?,?,?,?,?,?)`, g.ID, g.ParentBindingID, g.UserID, g.ClusterID, g.IssuedBy, string(ns), string(actions), g.ExpiresAt.UTC(), g.Reason); err != nil {
		return err
	}
	if err := writeAuditEvent(ctx, tx, &AuditEvent{UserID: g.IssuedBy, ClusterID: g.ClusterID, Action: "grant.delegate.created", GrantID: g.ID, ResourceKind: "User", ResourceName: g.UserID, Status: "success"}); err != nil {
		return err
	}
	return nil
}

func policyContains(p *DelegationPolicy, g ClusterDelegation) bool {
	if len(g.Namespaces) == 0 || len(g.Actions) == 0 {
		return false
	}
	for _, ns := range g.Namespaces {
		if ns == "" || ns == "*" || !slices.Contains(p.Namespaces, ns) {
			return false
		}
	}
	for _, a := range g.Actions {
		switch a {
		case "read", "logs", "operate", "exec":
		default:
			return false
		}
		if !slices.Contains(p.Actions, a) {
			return false
		}
	}
	return true
}

func revokeDelegations(ctx context.Context, tx *sql.Tx, predicate string, args ...any) error {
	_, err := tx.ExecContext(ctx, "UPDATE cluster_delegations SET revoked_at=? WHERE revoked_at IS NULL AND ("+predicate+")", append([]any{time.Now().UTC()}, args...)...)
	return err
}

func (st *clusterDelegationStore) Revoke(ctx context.Context, actor, cluster, id string) error {
	now := time.Now().UTC()
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE cluster_delegations SET revoked_at=? WHERE id=? AND issued_by=? AND cluster_id=? AND revoked_at IS NULL
 AND parent_binding_id IN (SELECT b.binding_id FROM cluster_role_bindings b JOIN users u ON u.id=b.user_id JOIN roles r ON r.id=u.role_id
 WHERE b.user_id=? AND b.cluster_id=? AND u.status='active' AND r.name='user' AND (b.expires_at IS NULL OR b.expires_at>?))`, now, id, actor, cluster, actor, cluster, now)
	if err != nil {
		return err
	}
	if err = ensureAffected(res, "revoke delegated grant"); err != nil {
		return err
	}
	if err = writeAuditEvent(ctx, tx, &AuditEvent{UserID: actor, ClusterID: cluster, Action: "grant.delegate.revoked", GrantID: id, Status: "success"}); err != nil {
		return err
	}
	return tx.Commit()
}

func (st *clusterDelegationStore) Effective(ctx context.Context, user, cluster string, now time.Time) ([]ClusterDelegation, error) {
	return effectiveClusterDelegations(ctx, st.s.db, user, cluster, now)
}

func effectiveClusterDelegations(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, user, cluster string, now time.Time) ([]ClusterDelegation, error) {
	rows, err := db.QueryContext(ctx, `SELECT g.id,g.parent_binding_id,g.issued_by,g.namespaces,g.actions,g.expires_at,g.reason,b.expires_at,COALESCE(b.delegation_policy,'null')
 FROM cluster_delegations g JOIN cluster_role_bindings b ON b.binding_id=g.parent_binding_id AND b.user_id=g.issued_by AND b.cluster_id=g.cluster_id
 JOIN users u ON u.id=g.issued_by JOIN roles r ON r.id=u.role_id JOIN clusters c ON c.id=g.cluster_id
 WHERE g.user_id=? AND g.cluster_id=? AND g.revoked_at IS NULL AND u.status='active' AND r.name='user' ORDER BY g.id`, user, cluster)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClusterDelegation
	for rows.Next() {
		g := ClusterDelegation{UserID: user, ClusterID: cluster}
		var ns, actions, raw string
		var expiry sql.NullTime
		if err = rows.Scan(&g.ID, &g.ParentBindingID, &g.IssuedBy, &ns, &actions, &g.ExpiresAt, &g.Reason, &expiry, &raw); err != nil {
			return nil, err
		}
		if !g.ExpiresAt.After(now) || (expiry.Valid && (!expiry.Time.After(now) || g.ExpiresAt.After(expiry.Time))) {
			continue
		}
		var policy *DelegationPolicy
		if err = json.Unmarshal([]byte(raw), &policy); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(ns), &g.Namespaces); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(actions), &g.Actions); err != nil {
			return nil, err
		}
		if policy != nil && policyContains(policy, g) {
			out = append(out, g)
		}
	}
	return out, rows.Err()
}

func (st *clusterDelegationStore) ListIssued(ctx context.Context, actor, bindingID string) ([]ClusterDelegation, error) {
	rows, err := st.s.db.QueryContext(ctx, `SELECT g.id,g.user_id,g.cluster_id,g.namespaces,g.actions,g.expires_at,g.revoked_at,g.reason
 FROM cluster_delegations g JOIN cluster_role_bindings b ON b.binding_id=g.parent_binding_id AND b.user_id=g.issued_by
 JOIN users u ON u.id=b.user_id JOIN roles r ON r.id=u.role_id
 WHERE g.parent_binding_id=? AND g.issued_by=? AND u.status='active' AND r.name='user'
 AND (b.expires_at IS NULL OR b.expires_at>?) ORDER BY g.id`, bindingID, actor, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClusterDelegation{}
	for rows.Next() {
		g := ClusterDelegation{ParentBindingID: bindingID, IssuedBy: actor}
		var ns, actions string
		var revoked sql.NullTime
		if err = rows.Scan(&g.ID, &g.UserID, &g.ClusterID, &ns, &actions, &g.ExpiresAt, &revoked, &g.Reason); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(ns), &g.Namespaces); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(actions), &g.Actions); err != nil {
			return nil, err
		}
		if revoked.Valid {
			g.RevokedAt = &revoked.Time
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
