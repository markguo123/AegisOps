package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/k8s-ai/k8s-ai/internal/security"
	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	ErrInvalidAccessRequest   = errors.New("store: invalid access request")
	ErrAccessRequestForbidden = errors.New("store: access request forbidden")
	ErrAccessRequestLimit     = errors.New("store: access request submission limit")
)

const (
	RequestPendingLocation     = "pending_location"
	RequestPendingConfirmation = "pending_confirmation"
	RequestPendingReview       = "pending_review"
	RequestNeedsInfo           = "needs_info"
	RequestApproved            = "approved"
	RequestRejected            = "rejected"
	RequestWithdrawn           = "withdrawn"
	// maxAccessRequestDays 是限时申请与限时批准的上限；长期申请不设到期时间。
	maxAccessRequestDays = 30
)

// AccessRequestInput accepts user choices, never roles, arbitrary actions,
// another applicant identity, or an internal cluster ID.
type AccessRequestInput struct {
	EntryID        string   `json:"entryId"`
	CatalogVersion int64    `json:"catalogVersion"`
	ClusterName    string   `json:"clusterName"`
	Namespace      string   `json:"namespace"`
	Application    string   `json:"application"`
	Environment    string   `json:"environment"`
	Team           string   `json:"team"`
	Capabilities   []string `json:"capabilities"`
	DurationDays   int      `json:"durationDays"`
	// LongTerm 表示不设到期时间；此时 DurationDays 必须为 0。旧记录缺省为 false。
	LongTerm bool   `json:"longTerm,omitempty"`
	Reason   string `json:"reason"`
}

type RequestTarget struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// IdentitySnapshot 记录一次操作当时的账号信息。旧记录没有该字段时，
// 管理端不得把当前姓名当作申请当时的姓名展示。
type IdentitySnapshot struct {
	UserID      string    `json:"userId"`
	Username    string    `json:"username"`
	DisplayName string    `json:"displayName,omitempty"`
	Source      string    `json:"source,omitempty"`
	At          time.Time `json:"at"`
}

type AccessRequestEvent struct {
	Version int64             `json:"version"`
	Event   string            `json:"event"`
	Status  string            `json:"status"`
	Note    string            `json:"note"`
	At      time.Time         `json:"at"`
	Actor   *IdentitySnapshot `json:"actor,omitempty"`
}

type AccessRequest struct {
	ID          string               `json:"id"`
	ApplicantID string               `json:"-"`
	Applicant   *IdentitySnapshot    `json:"applicant,omitempty"`
	Input       AccessRequestInput   `json:"input"`
	Target      *RequestTarget       `json:"target,omitempty"`
	Actions     []string             `json:"actions"`
	Status      string               `json:"status"`
	Version     int64                `json:"version"`
	CreatedAt   time.Time            `json:"createdAt"`
	UpdatedAt   time.Time            `json:"updatedAt"`
	Timeline    []AccessRequestEvent `json:"timeline"`
	Approval    *RequestApproval     `json:"approval,omitempty"`
	// Internal bindings are never serialized to the applicant.
	ClusterID string `json:"-"`
}

type AccessRequestAction struct {
	Action          string              `json:"action"`
	ExpectedVersion int64               `json:"expectedVersion"`
	Input           *AccessRequestInput `json:"input,omitempty"`
}

// AccessRequestSearch 是管理端「全部申请」的检索条件；状态与时间在数据库侧过滤，
// q 同时匹配用户名、显示名、集群名与申请数据（含 Namespace）。
type AccessRequestSearch struct {
	Query  string     `json:"q,omitempty"`
	Status string     `json:"status,omitempty"`
	From   *time.Time `json:"from,omitempty"`
	To     *time.Time `json:"to,omitempty"`
	Offset int        `json:"offset"`
	Limit  int        `json:"limit"`
}

type AccessRequestStore interface {
	Submit(context.Context, string, string, AccessRequestInput) (AccessRequest, error)
	ListOwn(context.Context, string, int, int) ([]AccessRequest, error)
	GetOwn(context.Context, string, string) (AccessRequest, error)
	ActOwn(context.Context, string, string, AccessRequestAction) (AccessRequest, error)
	ReviewQueue(context.Context, string, int, int) ([]AdminAccessRequest, error)
	Search(context.Context, string, AccessRequestSearch) ([]AdminAccessRequest, error)
	ReviewDetail(context.Context, string, string) (AdminAccessRequest, error)
	Decide(context.Context, string, string, string, RequestDecision) (AdminAccessRequest, error)
	Notifications(context.Context, string) ([]AccessNotification, error)
}
type accessRequestStore struct{ s *dbStore }

func (s *dbStore) AccessRequests() AccessRequestStore { return &accessRequestStore{s} }

func migrateAccessRequests(ctx context.Context, tx *sql.Tx, d dialect) error {
	tables := []tableSpec{
		{name: "access_requests", cols: []column{
			{name: "id", kind: colText, primary: true}, {name: "applicant_id", kind: colText},
			{name: "key_hash", kind: colText}, {name: "fingerprint", kind: colText},
			{name: "cluster_id", kind: colText}, {name: "status", kind: colText}, {name: "version", kind: colInt},
			{name: "data", kind: colLong}, {name: "created_at", kind: colTime}, {name: "updated_at", kind: colTime},
		}},
		{name: "access_request_events", primaryKey: []string{"request_id", "version"}, cols: []column{
			{name: "request_id", kind: colText}, {name: "version", kind: colInt}, {name: "actor_id", kind: colText},
			{name: "event", kind: colText}, {name: "snapshot", kind: colLong}, {name: "created_at", kind: colTime},
		}},
	}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return err
		}
	}
	for _, idx := range []indexSpec{
		{name: "idx_access_request_key", table: "access_requests", cols: "applicant_id,key_hash", unique: true},
		{name: "idx_access_request_owner", table: "access_requests", cols: "applicant_id,created_at"},
	} {
		var ddl string
		if idx.unique {
			ddl = d.createUniqueIndex(idx.name, idx.table, idx.cols)
		} else {
			ddl = d.createIndex(idx.name, idx.table, idx.cols)
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil && !d.isDuplicateIndexErr(err) {
			return err
		}
	}
	return nil
}

// RequestActions is also checked at the storage boundary, so alternate callers
// cannot smuggle extra actions into a later approval snapshot.
func RequestActions(choices []string) ([]string, error) {
	if len(choices) == 0 {
		return nil, ErrInvalidAccessRequest
	}
	seen := map[string]bool{}
	for _, c := range choices {
		if seen[c] || (c != "diagnose" && c != "operate" && c != "exec") {
			return nil, ErrInvalidAccessRequest
		}
		seen[c] = true
	}
	a := []string{"read"}
	if seen["diagnose"] {
		a = append(a, "logs")
	}
	if seen["operate"] || seen["exec"] {
		a = append(a, "operate")
	}
	if seen["exec"] {
		a = append(a, "exec")
	}
	return a, nil
}

func validateRequest(in AccessRequestInput) error {
	if _, err := RequestActions(in.Capabilities); err != nil {
		return err
	}
	if in.LongTerm {
		if in.DurationDays != 0 {
			return ErrInvalidAccessRequest
		}
	} else if in.DurationDays < 1 || in.DurationDays > maxAccessRequestDays {
		return ErrInvalidAccessRequest
	}
	if strings.TrimSpace(in.Reason) == "" {
		return ErrInvalidAccessRequest
	}
	if in.Namespace != "" && len(validation.IsDNS1123Label(in.Namespace)) != 0 {
		return ErrInvalidAccessRequest
	}
	if in.EntryID == "" && strings.TrimSpace(in.ClusterName) == "" && strings.TrimSpace(in.Application) == "" {
		return ErrInvalidAccessRequest
	}
	if in.EntryID != "" && (len(in.EntryID) != 32 || in.CatalogVersion < 1) {
		return ErrInvalidAccessRequest
	}
	if in.EntryID == "" && in.CatalogVersion != 0 {
		return ErrInvalidAccessRequest
	}
	for _, f := range []struct {
		s   string
		max int
	}{{in.EntryID, 32}, {in.ClusterName, 100}, {in.Namespace, 63}, {in.Application, 200}, {in.Environment, 100}, {in.Team, 100}, {in.Reason, 2000}} {
		if !utf8.ValidString(f.s) || utf8.RuneCountInString(f.s) > f.max || strings.IndexFunc(f.s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) >= 0 {
			return ErrInvalidAccessRequest
		}
	}
	return nil
}

func requestSanitize(in AccessRequestInput) AccessRequestInput {
	r := security.NewRedactor()
	in.ClusterName = r.Redact(in.ClusterName)
	in.Application = r.Redact(in.Application)
	in.Environment = r.Redact(in.Environment)
	in.Team = r.Redact(in.Team)
	in.Reason = r.Redact(in.Reason)
	return in
}

func requestActor(ctx context.Context, tx *sql.Tx, d dialect, id string) error {
	q := `SELECT r.name,u.status FROM users u JOIN roles r ON r.id=u.role_id WHERE u.id=?`
	if d.name() == "mysql" {
		q += " FOR UPDATE"
	}
	var role, status string
	if err := tx.QueryRowContext(ctx, q, id).Scan(&role, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAccessRequestForbidden
		}
		return err
	}
	if role != "user" || status != "active" {
		return ErrAccessRequestForbidden
	}
	return nil
}

func newRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// identitySnapshot 读取操作当时的账号信息，来源口径与用户列表一致。
// 账号不存在时返回 nil，由调用方按「身份信息缺失」处理。
func identitySnapshot(ctx context.Context, tx *sql.Tx, userID string, at time.Time) (*IdentitySnapshot, error) {
	var s IdentitySnapshot
	err := tx.QueryRowContext(ctx, `SELECT u.id,u.username,COALESCE(u.display_name,''),
		CASE WHEN NOT EXISTS(SELECT 1 FROM user_identities i WHERE i.user_id=u.id) THEN 'local'
		 WHEN (SELECT MIN(i.issuer) FROM user_identities i WHERE i.user_id=u.id) LIKE 'portal:%' THEN 'portal'
		 WHEN u.password_hash='' THEN 'oidc' ELSE 'local+oidc' END
		FROM users u WHERE u.id=?`, userID).Scan(&s.UserID, &s.Username, &s.DisplayName, &s.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.At = at
	return &s, nil
}

func scanAccessRequest(row interface{ Scan(...any) error }) (AccessRequest, error) {
	var r AccessRequest
	var data string
	err := row.Scan(&data, &r.ApplicantID, &r.ClusterID)
	if err != nil {
		return r, mapErr(err, "read access request")
	}
	if err = json.Unmarshal([]byte(data), &r); err != nil {
		return AccessRequest{}, err
	}
	return r, nil
}

func bindRequestCatalog(ctx context.Context, tx *sql.Tx, r *AccessRequest) error {
	r.ClusterID = ""
	r.Target = nil
	r.Status = RequestPendingLocation
	if r.Input.EntryID == "" {
		return nil
	} // Never look up handwritten target names.
	var cluster, name string
	var version int64
	err := tx.QueryRowContext(ctx, `SELECT a.cluster_id,a.name,a.version FROM access_catalog a JOIN clusters c ON c.id=a.cluster_id WHERE a.entry_id=? AND a.enabled=1`, r.Input.EntryID).Scan(&cluster, &name, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConcurrentUpdate
	}
	if err != nil {
		return err
	}
	if version != r.Input.CatalogVersion {
		return ErrConcurrentUpdate
	}
	// Displayed target comes from the exact public entry version, not user text.
	r.Input.ClusterName = name
	if r.Input.Namespace != "" {
		r.ClusterID = cluster
		r.Target = &RequestTarget{Name: name, Namespace: r.Input.Namespace}
		r.Status = RequestPendingReview
	}
	return nil
}

func requestHistory(ctx context.Context, tx *sql.Tx, r *AccessRequest, actor string, snapshot *IdentitySnapshot, event, note string) error {
	r.Timeline = append(r.Timeline, AccessRequestEvent{Version: r.Version, Event: event, Status: r.Status, Note: note, At: r.UpdatedAt, Actor: snapshot})
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO access_request_events(request_id,version,actor_id,event,snapshot,created_at) VALUES(?,?,?,?,?,?)`, r.ID, r.Version, actor, event, string(payload), r.UpdatedAt); err != nil {
		return err
	}
	return writeAuditEvent(ctx, tx, &AuditEvent{UserID: actor, Action: "access_request." + event, ResourceKind: "AccessRequest", ResourceName: r.ID, Status: "success"})
}

func (st *accessRequestStore) Submit(ctx context.Context, owner, key string, in AccessRequestInput) (AccessRequest, error) {
	if len(key) < 8 || len(key) > 128 || strings.IndexFunc(key, unicode.IsControl) >= 0 {
		return AccessRequest{}, ErrInvalidAccessRequest
	}
	if err := validateRequest(in); err != nil {
		return AccessRequest{}, err
	}
	secret, err := st.s.sessionIdempotencySecret(ctx)
	if err != nil {
		return AccessRequest{}, err
	}
	material, _ := json.Marshal(in)
	fp := idempotencyFingerprint(secret, owner, "access-request.submit", string(material))
	keyHash := idempotencyFingerprint(secret, owner, "access-request.key", key)
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return AccessRequest{}, err
	}
	defer tx.Rollback()
	if err = requestActor(ctx, tx, st.s.dialect, owner); err != nil {
		return AccessRequest{}, err
	}
	var existing, oldFP string
	err = tx.QueryRowContext(ctx, "SELECT id,fingerprint FROM access_requests WHERE applicant_id=? AND key_hash=?", owner, keyHash).Scan(&existing, &oldFP)
	if err == nil {
		if oldFP != fp {
			return AccessRequest{}, ErrIdempotencyConflict
		}
		r, e := scanAccessRequest(tx.QueryRowContext(ctx, "SELECT data,applicant_id,cluster_id FROM access_requests WHERE id=? AND applicant_id=?", existing, owner))
		return r, e
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AccessRequest{}, err
	}
	now := time.Now().UTC()
	var recent, pending int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM access_requests WHERE applicant_id=? AND created_at>=?", owner, now.Add(-time.Minute)).Scan(&recent); err != nil {
		return AccessRequest{}, err
	}
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM access_requests WHERE applicant_id=? AND status NOT IN (?,?,?)", owner, RequestApproved, RequestRejected, RequestWithdrawn).Scan(&pending); err != nil {
		return AccessRequest{}, err
	}
	if recent >= 5 || pending >= 20 {
		return AccessRequest{}, ErrAccessRequestLimit
	}
	id, err := newRequestID()
	if err != nil {
		return AccessRequest{}, err
	}
	actions, _ := RequestActions(in.Capabilities)
	r := AccessRequest{ID: id, ApplicantID: owner, Input: requestSanitize(in), Actions: actions, Version: 1, CreatedAt: now, UpdatedAt: now, Timeline: []AccessRequestEvent{}}
	if r.Applicant, err = identitySnapshot(ctx, tx, owner, now); err != nil {
		return AccessRequest{}, err
	}
	if err = bindRequestCatalog(ctx, tx, &r); err != nil {
		return AccessRequest{}, err
	}
	if err = requestHistory(ctx, tx, &r, owner, r.Applicant, "submitted", "申请已受理，目标与权限以后续确认和批准结果为准"); err != nil {
		return AccessRequest{}, err
	}
	data, _ := json.Marshal(r)
	if _, err = tx.ExecContext(ctx, `INSERT INTO access_requests(id,applicant_id,key_hash,fingerprint,cluster_id,status,version,data,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, r.ID, owner, keyHash, fp, r.ClusterID, r.Status, r.Version, string(data), now, now); err != nil {
		return AccessRequest{}, err
	}
	return r, tx.Commit()
}

func (st *accessRequestStore) GetOwn(ctx context.Context, owner, id string) (AccessRequest, error) {
	return scanAccessRequest(st.s.db.QueryRowContext(ctx, `SELECT a.data,a.applicant_id,a.cluster_id FROM access_requests a JOIN users u ON u.id=a.applicant_id WHERE a.id=? AND a.applicant_id=? AND u.status='active'`, id, owner))
}

func (st *accessRequestStore) ListOwn(ctx context.Context, owner string, offset, limit int) ([]AccessRequest, error) {
	if offset < 0 || limit < 1 || limit > 100 {
		return nil, ErrInvalidAccessRequest
	}
	rows, err := st.s.db.QueryContext(ctx, `SELECT a.data,a.applicant_id,a.cluster_id FROM access_requests a JOIN users u ON u.id=a.applicant_id WHERE a.applicant_id=? AND u.status='active' ORDER BY a.created_at DESC,a.id DESC LIMIT ? OFFSET ?`, owner, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccessRequest{}
	for rows.Next() {
		r, err := scanAccessRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *accessRequestStore) ActOwn(ctx context.Context, owner, id string, a AccessRequestAction) (AccessRequest, error) {
	if a.ExpectedVersion < 1 || (a.Action != "withdraw" && a.Action != "supplement" && a.Action != "confirm") {
		return AccessRequest{}, ErrInvalidAccessRequest
	}
	if (a.Action == "supplement") != (a.Input != nil) {
		return AccessRequest{}, ErrInvalidAccessRequest
	}
	if a.Input != nil {
		if err := validateRequest(*a.Input); err != nil {
			return AccessRequest{}, err
		}
	}
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return AccessRequest{}, err
	}
	defer tx.Rollback()
	if err = requestActor(ctx, tx, st.s.dialect, owner); err != nil {
		return AccessRequest{}, err
	}
	r, err := scanAccessRequest(tx.QueryRowContext(ctx, "SELECT data,applicant_id,cluster_id FROM access_requests WHERE id=? AND applicant_id=?", id, owner))
	if err != nil {
		return r, err
	}
	if r.Version != a.ExpectedVersion || r.Status == RequestApproved || r.Status == RequestRejected || r.Status == RequestWithdrawn {
		return AccessRequest{}, ErrConcurrentUpdate
	}
	snapshot, err := identitySnapshot(ctx, tx, owner, time.Now().UTC())
	if err != nil {
		return AccessRequest{}, err
	}
	switch a.Action {
	case "withdraw":
		r.Status = RequestWithdrawn
	case "supplement":
		if r.Status != RequestNeedsInfo && r.Status != RequestPendingLocation && r.Status != RequestPendingConfirmation {
			return AccessRequest{}, ErrConcurrentUpdate
		}
		r.Input = requestSanitize(*a.Input)
		r.Actions, _ = RequestActions(r.Input.Capabilities)
		if err = bindRequestCatalog(ctx, tx, &r); err != nil {
			return AccessRequest{}, err
		}
	case "confirm":
		if r.Status != RequestPendingConfirmation || r.Target == nil || r.ClusterID == "" {
			return AccessRequest{}, ErrConcurrentUpdate
		}
		var target string
		if err = tx.QueryRowContext(ctx, "SELECT id FROM clusters WHERE id=?", r.ClusterID).Scan(&target); err != nil {
			return AccessRequest{}, ErrConcurrentUpdate
		}
		r.Status = RequestPendingReview
	}
	r.Version++
	r.UpdatedAt = time.Now().UTC()
	if err = requestHistory(ctx, tx, &r, owner, snapshot, a.Action, ""); err != nil {
		return AccessRequest{}, err
	}
	data, _ := json.Marshal(r)
	res, err := tx.ExecContext(ctx, "UPDATE access_requests SET cluster_id=?,status=?,version=?,data=?,updated_at=? WHERE id=? AND applicant_id=? AND version=?", r.ClusterID, r.Status, r.Version, string(data), r.UpdatedAt, r.ID, owner, a.ExpectedVersion)
	if err != nil {
		return AccessRequest{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return AccessRequest{}, err
	}
	if n != 1 {
		return AccessRequest{}, ErrConcurrentUpdate
	}
	return r, tx.Commit()
}
