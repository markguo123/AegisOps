package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/k8s-ai/k8s-ai/internal/security"
	"k8s.io/apimachinery/pkg/util/validation"
)

type RequestApproval struct {
	ClusterID string    `json:"clusterId"`
	Namespace string    `json:"namespace"`
	Actions   []string  `json:"actions"`
	ExpiresAt time.Time `json:"expiresAt"`
}
type AdminAccessRequest struct {
	Request         AccessRequest `json:"request"`
	ApplicantID     string        `json:"applicantId"`
	ClusterID       string        `json:"clusterId"`
	CoveredActions  []string      `json:"coveredActions"`
	MissingActions  []string      `json:"missingActions"`
	MaxDurationDays int           `json:"maxDurationDays"`
	MaxExpiresAt    *time.Time    `json:"maxExpiresAt,omitempty"`
}
type RequestDecision struct {
	Action          string   `json:"action"`
	ExpectedVersion int64    `json:"expectedVersion"`
	ClusterID       string   `json:"clusterId,omitempty"`
	PublicName      string   `json:"publicName,omitempty"`
	Namespace       string   `json:"namespace,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
	DurationDays    int      `json:"durationDays,omitempty"`
	Note            string   `json:"note"`
}
type AccessNotification struct {
	ID        string    `json:"id"`
	RequestID string    `json:"requestId"`
	Event     string    `json:"event"`
	CreatedAt time.Time `json:"createdAt"`
}

func migrateRequestDecisions(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, table := range []tableSpec{
		{name: "access_request_decisions", primaryKey: []string{"request_id", "actor_id", "key_hash"}, cols: []column{{name: "request_id", kind: colText}, {name: "actor_id", kind: colText}, {name: "key_hash", kind: colText}, {name: "fingerprint", kind: colText}}},
		{name: "access_request_grants", primaryKey: []string{"request_id", "source_id", "action"}, cols: []column{{name: "request_id", kind: colText}, {name: "source_id", kind: colText}, {name: "source_type", kind: colText}, {name: "action", kind: colText}, {name: "snapshot", kind: colLong}}},
		{name: "access_notifications", cols: []column{{name: "id", kind: colText, primary: true}, {name: "request_id", kind: colText}, {name: "user_id", kind: colText}, {name: "event", kind: colText}, {name: "created_at", kind: colTime}}},
	} {
		if _, err := tx.ExecContext(ctx, d.createTable(table)); err != nil {
			return err
		}
	}
	return nil
}

func decisionActor(ctx context.Context, tx *sql.Tx, d dialect, id string) (bool, error) {
	q := `SELECT r.name,u.status FROM users u JOIN roles r ON r.id=u.role_id WHERE u.id=?`
	if d.name() == "mysql" {
		q += " FOR UPDATE"
	}
	var role, status string
	if err := tx.QueryRowContext(ctx, q, id).Scan(&role, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrAccessRequestForbidden
		}
		return false, err
	}
	if status != "active" || (role != "admin" && role != "user") {
		return false, ErrAccessRequestForbidden
	}
	return role == "admin", nil
}

func reviewBinding(ctx context.Context, tx *sql.Tx, actor string, r AccessRequest, actions []string, days int) (string, error) {
	if r.ClusterID == "" || r.Target == nil {
		return "", ErrAccessRequestForbidden
	}
	var id, raw string
	var expiry sql.NullTime
	err := tx.QueryRowContext(ctx, `SELECT binding_id,COALESCE(delegation_policy,'null'),expires_at FROM cluster_role_bindings WHERE user_id=? AND cluster_id=?`, actor, r.ClusterID).Scan(&id, &raw, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAccessRequestForbidden
	}
	if err != nil {
		return "", err
	}
	var p *DelegationPolicy
	if err = json.Unmarshal([]byte(raw), &p); err != nil {
		return "", err
	}
	now := time.Now().UTC()
	if p == nil || days < 1 || days > p.MaxDays || (expiry.Valid && !expiry.Time.After(now)) || !policyContains(p, ClusterDelegation{Namespaces: []string{r.Target.Namespace}, Actions: actions}) {
		return "", ErrAccessRequestForbidden
	}
	return id, nil
}

func canReview(ctx context.Context, tx *sql.Tx, actor string, admin bool, r AccessRequest) error {
	if actor == r.ApplicantID {
		return ErrAccessRequestForbidden
	}
	if admin {
		return nil
	}
	if r.Status != RequestPendingReview && r.Status != RequestApproved && r.Status != RequestRejected && r.Status != RequestWithdrawn {
		return ErrAccessRequestForbidden
	}
	// Reuse the delegation subject boundary: a current administrator of this
	// target is handled by a platform administrator, never by a peer delegate.
	var recipientBinding int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM cluster_role_bindings WHERE user_id=? AND cluster_id=? AND (expires_at IS NULL OR expires_at>?)", r.ApplicantID, r.ClusterID, time.Now().UTC()).Scan(&recipientBinding); err != nil {
		return err
	}
	if recipientBinding > 0 {
		return ErrAccessRequestForbidden
	}
	// A delegated reviewer must currently be able to issue the complete set of
	// requested actions within a positive remaining lifetime. Signing caps the
	// selected duration at the binding's actual expiry, including partial days.
	_, err := reviewBinding(ctx, tx, actor, r, r.Actions, 1)
	return err
}

func (st *accessRequestStore) ReviewQueue(ctx context.Context, actor string, offset, limit int) ([]AdminAccessRequest, error) {
	if offset < 0 || limit < 1 || limit > 100 {
		return nil, ErrInvalidAccessRequest
	}
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	admin, err := decisionActor(ctx, tx, st.s.dialect, actor)
	if err != nil {
		return nil, err
	}
	out := []AdminAccessRequest{}
	scanOffset, skipped := 0, 0
	if admin {
		scanOffset = offset
		skipped = offset
	}
	for {
		query := `SELECT a.data,a.applicant_id,a.cluster_id FROM access_requests a WHERE a.status NOT IN (?,?,?) AND a.applicant_id<>?`
		args := []any{RequestApproved, RequestRejected, RequestWithdrawn, actor}
		if !admin {
			query += ` AND a.status=? AND EXISTS (SELECT 1 FROM cluster_role_bindings b WHERE b.user_id=? AND b.cluster_id=a.cluster_id AND (b.expires_at IS NULL OR b.expires_at>?))`
			args = append(args, RequestPendingReview, actor, time.Now().UTC())
		}
		query += " ORDER BY a.created_at,a.id LIMIT 200 OFFSET ?"
		args = append(args, scanOffset)
		rows, e := tx.QueryContext(ctx, query, args...)
		if e != nil {
			return nil, e
		}
		batch := []AccessRequest{}
		for rows.Next() {
			r, e := scanAccessRequest(rows)
			if e != nil {
				rows.Close()
				return nil, e
			}
			batch = append(batch, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, r := range batch {
			if err = canReview(ctx, tx, actor, admin, r); err != nil {
				if errors.Is(err, ErrAccessRequestForbidden) {
					continue
				}
				return nil, err
			}
			if skipped < offset {
				skipped++
				continue
			}
			out = append(out, AdminAccessRequest{Request: r, ApplicantID: r.ApplicantID, ClusterID: r.ClusterID})
			if len(out) == limit {
				return out, nil
			}
		}
		if len(batch) < 200 {
			return out, nil
		}
		scanOffset += 200
	}
}

func (st *accessRequestStore) ReviewDetail(ctx context.Context, actor, id string) (AdminAccessRequest, error) {
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return AdminAccessRequest{}, err
	}
	defer tx.Rollback()
	admin, err := decisionActor(ctx, tx, st.s.dialect, actor)
	if err != nil {
		return AdminAccessRequest{}, err
	}
	r, err := scanAccessRequest(tx.QueryRowContext(ctx, "SELECT data,applicant_id,cluster_id FROM access_requests WHERE id=?", id))
	if err != nil {
		return AdminAccessRequest{}, err
	}
	if err = canReview(ctx, tx, actor, admin, r); err != nil {
		if errors.Is(err, ErrAccessRequestForbidden) {
			return AdminAccessRequest{}, ErrNotFound
		}
		return AdminAccessRequest{}, err
	}
	return AdminAccessRequest{Request: r, ApplicantID: r.ApplicantID, ClusterID: r.ClusterID}, nil
}

func (st *accessRequestStore) Decide(ctx context.Context, actor, id, key string, d RequestDecision) (AdminAccessRequest, error) {
	if len(key) < 8 || len(key) > 128 || strings.IndexFunc(key, unicode.IsControl) >= 0 || d.ExpectedVersion < 1 || strings.TrimSpace(d.Note) == "" || !utf8.ValidString(d.Note) || utf8.RuneCountInString(d.Note) > 2000 {
		return AdminAccessRequest{}, ErrInvalidAccessRequest
	}
	if d.Action != "approve" && d.Action != "reject" && d.Action != "request_info" && d.Action != "resolve" {
		return AdminAccessRequest{}, ErrInvalidAccessRequest
	}
	if d.Action != "resolve" && (d.ClusterID != "" || d.PublicName != "" || d.Namespace != "") {
		return AdminAccessRequest{}, ErrInvalidAccessRequest
	}
	if d.Action != "approve" && (len(d.Capabilities) > 0 || d.DurationDays != 0) {
		return AdminAccessRequest{}, ErrInvalidAccessRequest
	}
	secret, err := st.s.sessionIdempotencySecret(ctx)
	if err != nil {
		return AdminAccessRequest{}, err
	}
	material, _ := json.Marshal(d)
	fp := idempotencyFingerprint(secret, actor, "request.decision", string(material))
	kh := idempotencyFingerprint(secret, actor, "request.decision.key", key)
	// Applicant identity is immutable. Lock both principals in stable order
	// before reading the request, avoiding an approval/withdrawal lock inversion.
	var applicant string
	if err = st.s.db.QueryRowContext(ctx, "SELECT applicant_id FROM access_requests WHERE id=?", id).Scan(&applicant); err != nil {
		return AdminAccessRequest{}, mapErr(err, "read request applicant")
	}
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return AdminAccessRequest{}, err
	}
	defer tx.Rollback()
	if st.s.dialect.name() == "mysql" {
		principals := []string{actor}
		if applicant != actor {
			principals = append(principals, applicant)
		}
		slices.Sort(principals)
		for _, principal := range principals {
			var locked string
			if err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id=? FOR UPDATE", principal).Scan(&locked); err != nil {
				if errors.Is(err, sql.ErrNoRows) && principal == applicant && principal != actor && (d.Action == "reject" || d.Action == "request_info") {
					continue
				}
				return AdminAccessRequest{}, mapErr(err, "lock request principal")
			}
		}
	}
	admin, err := decisionActor(ctx, tx, st.s.dialect, actor)
	if err != nil {
		return AdminAccessRequest{}, err
	}
	r, err := scanAccessRequest(tx.QueryRowContext(ctx, "SELECT data,applicant_id,cluster_id FROM access_requests WHERE id=?", id))
	if err != nil {
		return AdminAccessRequest{}, err
	}
	if r.ApplicantID != applicant {
		return AdminAccessRequest{}, ErrConcurrentUpdate
	}
	if err = canReview(ctx, tx, actor, admin, r); err != nil {
		return AdminAccessRequest{}, ErrNotFound
	}
	var oldFP string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint FROM access_request_decisions WHERE request_id=? AND actor_id=? AND key_hash=?", id, actor, kh).Scan(&oldFP)
	if err == nil {
		if oldFP != fp {
			return AdminAccessRequest{}, ErrIdempotencyConflict
		}
		return AdminAccessRequest{Request: r, ApplicantID: r.ApplicantID, ClusterID: r.ClusterID}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AdminAccessRequest{}, err
	}
	if r.Version != d.ExpectedVersion || r.Status == RequestApproved || r.Status == RequestRejected || r.Status == RequestWithdrawn {
		return AdminAccessRequest{}, ErrConcurrentUpdate
	}
	if d.Action == "approve" || d.Action == "resolve" {
		if err = requestActor(ctx, tx, st.s.dialect, r.ApplicantID); err != nil {
			return AdminAccessRequest{}, err
		}
	}
	note := security.NewRedactor().Redact(d.Note)
	switch d.Action {
	case "resolve":
		if !admin || strings.TrimSpace(d.PublicName) == "" || utf8.RuneCountInString(d.PublicName) > 100 || strings.IndexFunc(d.PublicName, unicode.IsControl) >= 0 || len(validation.IsDNS1123Label(d.Namespace)) > 0 {
			return AdminAccessRequest{}, ErrInvalidAccessRequest
		}
		var target string
		if err = tx.QueryRowContext(ctx, "SELECT id FROM clusters WHERE id=?", d.ClusterID).Scan(&target); err != nil {
			return AdminAccessRequest{}, mapErr(err, "resolve request target")
		}
		r.ClusterID = target
		r.Input.EntryID = ""
		r.Input.CatalogVersion = 0
		r.Target = &RequestTarget{Name: security.NewRedactor().Redact(d.PublicName), Namespace: d.Namespace}
		r.Status = RequestPendingConfirmation
	case "request_info":
		r.Status = RequestNeedsInfo
	case "reject":
		r.Status = RequestRejected
	case "approve":
		if r.Status != RequestPendingReview || r.Target == nil || r.ClusterID == "" {
			return AdminAccessRequest{}, ErrConcurrentUpdate
		}
		if r.Input.EntryID != "" {
			var version int64
			err = tx.QueryRowContext(ctx, "SELECT version FROM access_catalog WHERE entry_id=? AND cluster_id=? AND enabled=1", r.Input.EntryID, r.ClusterID).Scan(&version)
			if err != nil || version != r.Input.CatalogVersion {
				return AdminAccessRequest{}, ErrConcurrentUpdate
			}
		}
		actions, e := RequestActions(d.Capabilities)
		if e != nil || d.DurationDays < 1 || d.DurationDays > r.Input.DurationDays {
			return AdminAccessRequest{}, ErrInvalidAccessRequest
		}
		for _, a := range actions {
			if !slices.Contains(r.Actions, a) {
				return AdminAccessRequest{}, ErrInvalidAccessRequest
			}
		}
		binding := ""
		if !admin {
			binding, err = reviewBinding(ctx, tx, actor, r, actions, d.DurationDays)
			if err != nil {
				return AdminAccessRequest{}, err
			}
		}
		if err = approveRequestTx(ctx, tx, &r, actor, binding, actions, d.DurationDays); err != nil {
			return AdminAccessRequest{}, err
		}
		r.Status = RequestApproved
	}
	r.Version++
	r.UpdatedAt = time.Now().UTC()
	if err = requestHistory(ctx, tx, &r, actor, d.Action, note); err != nil {
		return AdminAccessRequest{}, err
	}
	data, _ := json.Marshal(r)
	res, err := tx.ExecContext(ctx, "UPDATE access_requests SET cluster_id=?,status=?,version=?,data=?,updated_at=? WHERE id=? AND version=?", r.ClusterID, r.Status, r.Version, string(data), r.UpdatedAt, r.ID, d.ExpectedVersion)
	if err != nil {
		return AdminAccessRequest{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return AdminAccessRequest{}, err
	}
	if n != 1 {
		return AdminAccessRequest{}, ErrConcurrentUpdate
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO access_request_decisions(request_id,actor_id,key_hash,fingerprint) VALUES(?,?,?,?)", id, actor, kh, fp); err != nil {
		return AdminAccessRequest{}, err
	}
	nid, err := newRequestID()
	if err != nil {
		return AdminAccessRequest{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO access_notifications(id,request_id,user_id,event,created_at) VALUES(?,?,?,?,?)", nid, id, r.ApplicantID, d.Action, r.UpdatedAt); err != nil {
		return AdminAccessRequest{}, err
	}
	return AdminAccessRequest{Request: r, ApplicantID: r.ApplicantID, ClusterID: r.ClusterID}, tx.Commit()
}

type requestGrantSource struct {
	id, kind string
	actions  []string
	expiry   *time.Time
}

// approveRequestTx evaluates coverage at the requested end time, preserving
// old grants. Only missing actions are issued; all supporting sources are linked.
func approveRequestTx(ctx context.Context, tx *sql.Tx, r *AccessRequest, actor, binding string, actions []string, days int) error {
	now := time.Now().UTC()
	end := now.AddDate(0, 0, days)
	if binding != "" {
		var expiry sql.NullTime
		if err := tx.QueryRowContext(ctx, "SELECT expires_at FROM cluster_role_bindings WHERE binding_id=?", binding).Scan(&expiry); err != nil {
			return err
		}
		if expiry.Valid && expiry.Time.Before(end) {
			end = expiry.Time
		}
		if !end.After(now) {
			return ErrAccessRequestForbidden
		}
	}
	var cluster string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM clusters WHERE id=?", r.ClusterID).Scan(&cluster); err != nil {
		return mapErr(err, "approval target")
	}
	sources := []requestGrantSource{}
	rows, err := tx.QueryContext(ctx, `SELECT id,namespaces,permissions,expires_at FROM authz_grants WHERE principal_type='user' AND principal_id=? AND cluster_id=? AND scope_type='namespace' AND resource_profile='builtin_namespaced'`, r.ApplicantID, r.ClusterID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, ns, raw string
		var expiry sql.NullTime
		if err = rows.Scan(&id, &ns, &raw, &expiry); err != nil {
			rows.Close()
			return err
		}
		var names, acts []string
		if json.Unmarshal([]byte(ns), &names) != nil || json.Unmarshal([]byte(raw), &acts) != nil {
			rows.Close()
			return ErrInvalidAccessRequest
		}
		if len(names) == 0 || len(acts) == 0 {
			rows.Close()
			return ErrInvalidAccessRequest
		}
		for _, name := range names {
			if (name == "*" && len(names) != 1) || (name != "*" && len(validation.IsDNS1123Label(name)) > 0) {
				rows.Close()
				return ErrInvalidAccessRequest
			}
		}
		for _, action := range acts {
			switch action {
			case "read", "logs", "operate", "destroy", "exec", "secret.read", "*":
			default:
				rows.Close()
				return ErrInvalidAccessRequest
			}
		}
		if !slices.Contains(names, r.Target.Namespace) && !slices.Contains(names, "*") {
			continue
		}
		if slices.Contains(acts, "*") {
			continue
		}
		var e *time.Time
		if expiry.Valid {
			v := expiry.Time
			e = &v
		}
		sources = append(sources, requestGrantSource{id: id, kind: "grant", actions: acts, expiry: e})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, "SELECT binding_id,expires_at FROM cluster_role_bindings WHERE user_id=? AND cluster_id=?", r.ApplicantID, r.ClusterID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var expiry sql.NullTime
		if err = rows.Scan(&id, &expiry); err != nil {
			rows.Close()
			return err
		}
		var e *time.Time
		if expiry.Valid {
			v := expiry.Time
			e = &v
		}
		sources = append(sources, requestGrantSource{id: id, kind: "binding", actions: []string{"read", "logs", "operate", "exec"}, expiry: e})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	delegations, err := effectiveClusterDelegations(ctx, tx, r.ApplicantID, r.ClusterID, now)
	if err != nil {
		return err
	}
	for _, g := range delegations {
		if slices.Contains(g.Namespaces, r.Target.Namespace) {
			v := g.ExpiresAt
			sources = append(sources, requestGrantSource{id: g.ID, kind: "delegation", actions: g.Actions, expiry: &v})
		}
	}
	missing := []string{}
	for _, action := range actions {
		covered := false
		for _, s := range sources {
			if !slices.Contains(s.actions, action) || (s.expiry != nil && s.expiry.Before(end)) {
				continue
			}
			covered = true
			snapshot, _ := json.Marshal(struct {
				ClusterID string
				Namespace string
				ExpiresAt *time.Time
			}{r.ClusterID, r.Target.Namespace, s.expiry})
			if _, err = tx.ExecContext(ctx, "INSERT INTO access_request_grants(request_id,source_id,source_type,action,snapshot) VALUES(?,?,?,?,?)", r.ID, s.id, s.kind, action, string(snapshot)); err != nil {
				return err
			}
		}
		if !covered {
			missing = append(missing, action)
		}
	}
	if len(missing) > 0 {
		id, e := newRequestID()
		if e != nil {
			return e
		}
		if binding != "" {
			if err = createClusterDelegationTx(ctx, tx, ClusterDelegation{ID: id, ParentBindingID: binding, UserID: r.ApplicantID, ClusterID: r.ClusterID, IssuedBy: actor, Namespaces: []string{r.Target.Namespace}, Actions: missing, ExpiresAt: end, Reason: r.Input.Reason}); err != nil {
				return err
			}
		} else {
			ns, _ := json.Marshal([]string{r.Target.Namespace})
			acts, _ := json.Marshal(missing)
			if err = createAuthzGrant(ctx, tx, &AuthzGrant{ID: id, PrincipalType: "user", PrincipalID: r.ApplicantID, ClusterID: r.ClusterID, ScopeType: "namespace", ResourceProfile: "builtin_namespaced", Namespaces: string(ns), Permissions: string(acts), ExpiresAt: &end, CreatedBy: actor}); err != nil {
				return err
			}
		}
		for _, a := range missing {
			snapshot, _ := json.Marshal(struct {
				ClusterID string
				Namespace string
				ExpiresAt time.Time
			}{r.ClusterID, r.Target.Namespace, end})
			kind := "grant"
			if binding != "" {
				kind = "delegation"
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO access_request_grants(request_id,source_id,source_type,action,snapshot) VALUES(?,?,?,?,?)", r.ID, id, kind, a, string(snapshot)); err != nil {
				return err
			}
		}
	}
	r.Actions = actions
	r.Approval = &RequestApproval{ClusterID: r.ClusterID, Namespace: r.Target.Namespace, Actions: actions, ExpiresAt: end}
	return nil
}

func (st *accessRequestStore) Notifications(ctx context.Context, owner string) ([]AccessNotification, error) {
	rows, err := st.s.db.QueryContext(ctx, `SELECT n.id,n.request_id,n.event,n.created_at FROM access_notifications n JOIN users u ON u.id=n.user_id WHERE n.user_id=? AND u.status='active' ORDER BY n.created_at DESC,n.id DESC LIMIT 50`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccessNotification{}
	for rows.Next() {
		var n AccessNotification
		if err = rows.Scan(&n.ID, &n.RequestID, &n.Event, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
