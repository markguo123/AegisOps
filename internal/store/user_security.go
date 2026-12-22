package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrProtectedUser = errors.New("store: at least one active local administrator is required")
var ErrBuiltinUser = fmt.Errorf("store: builtin administrator is protected: %w", ErrProtectedUser)
var ErrConcurrentUpdate = errors.New("store: user security state changed; reload and retry")

// updateUser atomically changes security state and its revocation version.
// The platform is single-instance; the store lock also serializes service
// instances sharing this store. The check and write use one SQL transaction.
func (st *userStore) updateUser(ctx context.Context, u *User) error {
	return st.SaveUser(ctx, u, false, nil)
}

type UserBindings struct {
	ActorID  string
	Revision int64
	Upsert   []ClusterRoleBinding
	Remove   []string
}

// SaveUser commits the profile, role transition and delegation cleanup together.
func (st *userStore) SaveUser(ctx context.Context, u *User, create bool, change *UserBindings) error {
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var before string
	if change != nil && !create {
		var rev int64
		if err = tx.QueryRowContext(ctx, "SELECT role_id,binding_revision FROM users WHERE id=?", u.ID).Scan(&before, &rev); err != nil {
			return err
		}
		if rev != change.Revision {
			return ErrConcurrentUpdate
		}
	}
	if create {
		err = insertUser(ctx, tx, u)
	} else {
		err = updateUserTx(ctx, tx, u, st.s.legacyGuard == u.ID)
	}
	if err != nil {
		return err
	}
	if change != nil {
		rev := change.Revision
		if !create && before != u.RoleID {
			rev++
		}
		if err = putBindings(ctx, tx, u.ID, change.ActorID, rev, change.Upsert, change.Remove); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func updateUserTx(ctx context.Context, tx *sql.Tx, u *User, guarded bool) error {
	var password, roleID, status string
	var version int64
	var builtin bool
	var username string
	err := tx.QueryRowContext(ctx, `SELECT password_hash, role_id, status, session_version, (builtin_slot IS NOT NULL), username FROM users WHERE id=?`, u.ID).Scan(&password, &roleID, &status, &version, &builtin, &username)
	if err != nil {
		return mapErr(err, "get security state")
	}
	if version != u.SessionVersion {
		return ErrConcurrentUpdate
	}
	var oldRole, newRole string
	if roleID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT name FROM roles WHERE id=?`, roleID).Scan(&oldRole); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if u.RoleID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT name FROM roles WHERE id=?`, u.RoleID).Scan(&newRole); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if (builtin || guarded) && (newRole != "admin" || u.Status != "active" || u.PasswordHash == "" || u.Username != username) {
		return ErrBuiltinUser
	}
	if oldRole == "admin" && status == "active" && password != "" && (newRole != "admin" || u.Status != "active" || u.PasswordHash == "") {
		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN roles r ON r.id=u.role_id WHERE r.name='admin' AND u.status='active' AND u.password_hash<>'' AND u.id<>?`, u.ID).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			return ErrProtectedUser
		}
	}
	if password != u.PasswordHash || roleID != u.RoleID || status != u.Status {
		version++
	}
	u.UpdatedAt = time.Now().UTC()
	res, err := tx.ExecContext(ctx, `UPDATE users SET username=?, display_name=?, password_hash=?, role_id=?, status=?, email=?, session_version=?, updated_at=? WHERE id=?`, u.Username, u.DisplayName, u.PasswordHash, u.RoleID, u.Status, u.Email, version, u.UpdatedAt, u.ID)
	if err != nil {
		return fmt.Errorf("update user: %w", err)
	}
	if err := ensureAffected(res, "update user"); err != nil {
		return err
	}
	if u.Status != "active" || oldRole != newRole {
		if err := revokeDelegations(ctx, tx, "issued_by=? OR user_id=?", u.ID, u.ID); err != nil {
			return err
		}
	}
	if u.Status == "deleted" || oldRole != newRole {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET binding_revision=binding_revision+1 WHERE id=?", u.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM cluster_role_bindings WHERE user_id=?", u.ID); err != nil {
			return err
		}
	}
	if u.Status == "deleted" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM authz_grants WHERE principal_type='user' AND principal_id=?", u.ID); err != nil {
			return err
		}
	}
	u.SessionVersion = version
	return nil
}

// ProtectLegacyAdministrator records the operator-verified immutable ID.
func (st *userStore) ProtectLegacyAdministrator(ctx context.Context, id string) error {
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var protected string
	err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE builtin_slot=1").Scan(&protected)
	if err == nil {
		if protected != id {
			return ErrBuiltinUser
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE users SET builtin_slot=1 WHERE id=? AND status='active' AND password_hash<>''
 AND role_id IN (SELECT id FROM roles WHERE name='admin')
 AND NOT EXISTS (SELECT 1 FROM user_identities WHERE user_id=?)`, id, id)
	if err != nil {
		return err
	}
	if err = ensureAffected(res, "protect verified local administrator"); err != nil {
		return err
	}
	return tx.Commit()
}

// GuardLegacyAdmin runs before serving requests. A matching local administrator
// is protected provisionally, never promoted or adopted by username.
func GuardLegacyAdmin(ctx context.Context, s Store, name string) error {
	st, ok := s.Users().(*userStore)
	if !ok {
		return ErrProtectedUser
	}
	if name == "" {
		name = "admin"
	}
	var id string
	err := st.s.db.QueryRowContext(ctx, `SELECT u.id FROM users u JOIN roles r ON r.id=u.role_id
 WHERE u.username=? AND u.status='active' AND u.password_hash<>'' AND r.name='admin'
 AND NOT EXISTS(SELECT 1 FROM users WHERE builtin_slot=1)
 AND NOT EXISTS(SELECT 1 FROM user_identities WHERE user_id=u.id)`, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	st.s.legacyGuard = id
	return nil
}
