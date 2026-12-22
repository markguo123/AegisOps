package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

var ErrInvalidCatalog = errors.New("store: invalid access catalog")
var ErrCatalogForbidden = errors.New("store: access catalog administration forbidden")

// PublicCatalogEntry deliberately contains no internal target identity.
type PublicCatalogEntry struct {
	EntryID      string `json:"entryId"`
	Name         string `json:"name"`
	Environment  string `json:"environment"`
	Purpose      string `json:"purpose"`
	Instructions string `json:"instructions"`
	Version      int64  `json:"version"`
}

type CatalogConfiguration struct {
	PublicCatalogEntry
	Enabled bool `json:"enabled"`
}

type AccessCatalogStore interface {
	List(context.Context, string, int, int) ([]PublicCatalogEntry, error)
	Get(context.Context, string) (CatalogConfiguration, error)
	Put(context.Context, string, string, int64, CatalogConfiguration) (CatalogConfiguration, error)
}

type accessCatalogStore struct{ s *dbStore }

func (s *dbStore) AccessCatalog() AccessCatalogStore { return &accessCatalogStore{s} }

func migrateAccessCatalog(ctx context.Context, tx *sql.Tx, d dialect) error {
	_, err := tx.ExecContext(ctx, d.createTable(tableSpec{name: "access_catalog", primaryKey: []string{"cluster_id"}, cols: []column{
		{name: "cluster_id", kind: colText}, {name: "entry_id", kind: colText, unique: true},
		{name: "name", kind: colText}, {name: "environment", kind: colText},
		{name: "purpose", kind: colLong}, {name: "instructions", kind: colLong},
		{name: "enabled", kind: colBool}, {name: "version", kind: colInt},
	}}))
	return err
}

func (st *accessCatalogStore) List(ctx context.Context, query string, offset, limit int) ([]PublicCatalogEntry, error) {
	if offset < 0 || limit < 1 || limit > 100 || utf8.RuneCountInString(query) > 100 {
		return nil, ErrInvalidCatalog
	}
	// Literal search: user '%' and '_' must not become SQL wildcards.
	q := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.TrimSpace(query))
	rows, err := st.s.db.QueryContext(ctx, `SELECT a.entry_id,a.name,a.environment,a.purpose,a.instructions,a.version FROM access_catalog a JOIN clusters c ON c.id=a.cluster_id WHERE a.enabled=1 AND (a.name LIKE ? ESCAPE '!' OR a.environment LIKE ? ESCAPE '!') ORDER BY a.entry_id LIMIT ? OFFSET ?`, "%"+q+"%", "%"+q+"%", limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PublicCatalogEntry{}
	for rows.Next() {
		var e PublicCatalogEntry
		if err := rows.Scan(&e.EntryID, &e.Name, &e.Environment, &e.Purpose, &e.Instructions, &e.Version); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (st *accessCatalogStore) Get(ctx context.Context, clusterID string) (CatalogConfiguration, error) {
	var c CatalogConfiguration
	err := st.s.db.QueryRowContext(ctx, `SELECT a.entry_id,a.name,a.environment,a.purpose,a.instructions,a.version,a.enabled FROM access_catalog a JOIN clusters c ON c.id=a.cluster_id WHERE a.cluster_id=?`, clusterID).Scan(&c.EntryID, &c.Name, &c.Environment, &c.Purpose, &c.Instructions, &c.Version, &c.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		var id string
		err = st.s.db.QueryRowContext(ctx, "SELECT id FROM clusters WHERE id=?", clusterID).Scan(&id)
		return CatalogConfiguration{}, mapErr(err, "read catalog cluster")
	}
	return c, err
}

// Put shares the cluster deletion lock and commits configuration and audit
// together. Version zero creates an opt-in entry; subsequent writes use CAS.
func (st *accessCatalogStore) Put(ctx context.Context, clusterID, actor string, expected int64, c CatalogConfiguration) (CatalogConfiguration, error) {
	if expected < 0 || strings.TrimSpace(clusterID) == "" {
		return CatalogConfiguration{}, ErrInvalidCatalog
	}
	fields := []struct {
		value string
		max   int
	}{{c.Name, 100}, {c.Environment, 100}, {c.Purpose, 1000}, {c.Instructions, 2000}}
	for _, f := range fields {
		if !utf8.ValidString(f.value) || utf8.RuneCountInString(f.value) > f.max || strings.IndexFunc(f.value, func(r rune) bool { return unicode.IsControl(r) && !(f.max > 100 && (r == '\n' || r == '\t')) }) >= 0 {
			return CatalogConfiguration{}, ErrInvalidCatalog
		}
	}
	if c.Enabled && strings.TrimSpace(c.Name) == "" {
		return CatalogConfiguration{}, ErrInvalidCatalog
	}
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return CatalogConfiguration{}, err
	}
	defer tx.Rollback()
	var role, status string
	if err = tx.QueryRowContext(ctx, `SELECT r.name,u.status FROM users u JOIN roles r ON r.id=u.role_id WHERE u.id=?`, actor).Scan(&role, &status); err != nil {
		return CatalogConfiguration{}, mapErr(err, "read catalog actor")
	}
	if role != "admin" || status != "active" {
		return CatalogConfiguration{}, ErrCatalogForbidden
	}
	var id string
	if err = tx.QueryRowContext(ctx, "SELECT id FROM clusters WHERE id=?", clusterID).Scan(&id); err != nil {
		return CatalogConfiguration{}, mapErr(err, "read catalog cluster")
	}
	if expected == 0 {
		var buf [16]byte
		if _, err = rand.Read(buf[:]); err != nil {
			return CatalogConfiguration{}, err
		}
		c.EntryID = hex.EncodeToString(buf[:])
		_, err = tx.ExecContext(ctx, `INSERT INTO access_catalog(cluster_id,entry_id,name,environment,purpose,instructions,enabled,version) VALUES(?,?,?,?,?,?,?,1)`, clusterID, c.EntryID, c.Name, c.Environment, c.Purpose, c.Instructions, c.Enabled)
		if err != nil {
			if isUniqueViolation(err) {
				return CatalogConfiguration{}, ErrConcurrentUpdate
			}
			return CatalogConfiguration{}, err
		}
	} else {
		res, e := tx.ExecContext(ctx, `UPDATE access_catalog SET name=?,environment=?,purpose=?,instructions=?,enabled=?,version=version+1 WHERE cluster_id=? AND version=?`, c.Name, c.Environment, c.Purpose, c.Instructions, c.Enabled, clusterID, expected)
		if e != nil {
			return CatalogConfiguration{}, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return CatalogConfiguration{}, e
		}
		if n != 1 {
			return CatalogConfiguration{}, ErrConcurrentUpdate
		}
		if err = tx.QueryRowContext(ctx, "SELECT entry_id FROM access_catalog WHERE cluster_id=?", clusterID).Scan(&c.EntryID); err != nil {
			return CatalogConfiguration{}, err
		}
	}
	c.Version = expected + 1
	if err = writeAuditEvent(ctx, tx, &AuditEvent{UserID: actor, ClusterID: clusterID, Action: "access_catalog.updated", ResourceKind: "AccessCatalog", ResourceName: c.EntryID, Status: "success"}); err != nil {
		return CatalogConfiguration{}, err
	}
	return c, tx.Commit()
}
