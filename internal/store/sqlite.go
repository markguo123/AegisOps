package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"

	// pure-Go SQLite 驱动（无需 CGO，Windows 交叉编译 Linux amd64 可用）。
	_ "modernc.org/sqlite"
)

// OpenSQLite 打开或创建 path 处的 SQLite 库并返回 Store。
// URI 形式（如 ":memory:"、"file:...?...&=shared"）由底层驱动支持。
func OpenSQLite(path string, opts ...Option) (Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	// 单连接：串行化写事务，避免 in-memory/文件锁竞争。
	db.SetMaxOpenConns(1)
	s := newDBStore(db, sqliteDialect{}, opts...)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite %q: %w", path, err)
	}
	return s, nil
}

// ---- Users ----

type userStore struct{ s *dbStore }

func (st *userStore) Create(ctx context.Context, u *User) error {
	return insertUser(ctx, st.s.db, u)
}
func insertUser(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, u *User) error {
	now := time.Now()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	if u.UpdatedAt.IsZero() {
		u.UpdatedAt = now
	}
	var builtinSlot *int
	if u.IsBuiltin {
		slot := 1
		builtinSlot = &slot
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO users (id, username, display_name, password_hash, role_id, status, email, session_version, created_at, updated_at, builtin_slot)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.DisplayName, u.PasswordHash, u.RoleID, u.Status, u.Email, u.SessionVersion, u.CreatedAt, u.UpdatedAt, builtinSlot)
	return mapErr(err, "create user")
}

func (st *userStore) Get(ctx context.Context, id string) (*User, error) {
	u := &User{}
	var issuer sql.NullString
	err := st.s.db.QueryRowContext(ctx, `
		SELECT u.id, u.username, u.display_name, u.password_hash, u.role_id, u.status, u.email, u.session_version, u.created_at, u.updated_at, (u.builtin_slot IS NOT NULL),
		       (SELECT MIN(i.issuer) FROM user_identities i WHERE i.user_id = u.id)
		FROM users u WHERE u.id = ?`, id).
		Scan(&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.RoleID, &u.Status, &u.Email, &u.SessionVersion, &u.CreatedAt, &u.UpdatedAt, &u.IsBuiltin, &issuer)
	if err != nil {
		return nil, mapErr(err, "get user")
	}
	u.LegacyProtected = u.ID == st.s.legacyGuard
	u.Source = userSourceFrom(issuer, u.PasswordHash)
	return u, nil
}

// userSourceFrom 把「是否绑定外部身份」与「有没有本地口令」折成来源标识，口径见
// UserSource* 常量。外部身份用标量子查询取，不用 JOIN：user_identities.user_id
// 唯一，异常数据下也不会把行数放大。
func userSourceFrom(issuer sql.NullString, passwordHash string) string {
	if !issuer.Valid || issuer.String == "" {
		return ""
	}
	if strings.HasPrefix(issuer.String, "portal:") {
		return "portal"
	}
	if passwordHash == "" {
		return UserSourceOIDC
	}
	return UserSourceBoth
}

func (st *userStore) GetByUsername(ctx context.Context, username string) (*User, error) {
	u := &User{}
	err := st.s.db.QueryRowContext(ctx, `
		SELECT id, username, display_name, password_hash, role_id, status, email, session_version, created_at, updated_at, (builtin_slot IS NOT NULL)
		FROM users WHERE username = ?`, username).
		Scan(&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.RoleID, &u.Status, &u.Email, &u.SessionVersion, &u.CreatedAt, &u.UpdatedAt, &u.IsBuiltin)
	if err != nil {
		return nil, mapErr(err, "get user by username")
	}
	u.LegacyProtected = u.ID == st.s.legacyGuard
	return u, nil
}

func (st *userStore) Update(ctx context.Context, u *User) error {
	return st.updateUser(ctx, u)
}

func (st *userStore) List(ctx context.Context) ([]*User, error) {
	items, err := st.list(ctx, "ORDER BY u.created_at", nil)
	for _, u := range items {
		u.LegacyProtected = u.ID == st.s.legacyGuard
	}
	return items, err
}

func (st *userStore) list(ctx context.Context, suffix string, args []any) ([]*User, error) {
	return queryUsers(ctx, st.s.db, suffix, args)
}

func queryUsers(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, suffix string, args []any) ([]*User, error) {
	return queryUsersWithRole(ctx, db, "''", suffix, args)
}

func queryUsersWithRole(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, role, suffix string, args []any) ([]*User, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT u.id, u.username, u.display_name, u.password_hash, u.role_id, u.status, u.email, u.session_version, u.created_at, u.updated_at, (u.builtin_slot IS NOT NULL),
		       (SELECT MIN(i.issuer) FROM user_identities i WHERE i.user_id = u.id), `+role+`
		FROM users u `+suffix, args...)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u := &User{}
		var issuer sql.NullString
		if err := rows.Scan(&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.RoleID, &u.Status, &u.Email, &u.SessionVersion, &u.CreatedAt, &u.UpdatedAt, &u.IsBuiltin, &issuer, &u.DisplayRole); err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		u.Source = userSourceFrom(issuer, u.PasswordHash)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (st *userStore) Delete(ctx context.Context, id string) error {
	if id == st.s.legacyGuard {
		return ErrBuiltinUser
	}
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ? AND builtin_slot IS NULL`, id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	return ensureAffected(res, "delete user")
}

// ---- Roles ----

type roleStore struct{ s *dbStore }

func (st *roleStore) Create(ctx context.Context, r *Role) error {
	now := time.Now()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = now
	}
	perms, err := json.Marshal(r.Permissions)
	if err != nil {
		return fmt.Errorf("marshal role permissions: %w", err)
	}
	_, err = st.s.db.ExecContext(ctx, `
		INSERT INTO roles (id, name, description, permissions, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.Description, string(perms), r.CreatedAt, r.UpdatedAt)
	return mapErr(err, "create role")
}

func (st *roleStore) Get(ctx context.Context, id string) (*Role, error) {
	r := &Role{}
	var perms string
	err := st.s.db.QueryRowContext(ctx, `
		SELECT id, name, description, permissions, created_at, updated_at
		FROM roles WHERE id = ?`, id).
		Scan(&r.ID, &r.Name, &r.Description, &perms, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, mapErr(err, "get role")
	}
	if err := json.Unmarshal([]byte(perms), &r.Permissions); err != nil {
		return nil, fmt.Errorf("parse role permissions: %w", err)
	}
	if r.Permissions == nil {
		r.Permissions = []string{}
	}
	return r, nil
}

func (st *roleStore) Update(ctx context.Context, r *Role) error {
	perms, err := json.Marshal(r.Permissions)
	if err != nil {
		return fmt.Errorf("marshal role permissions: %w", err)
	}
	r.UpdatedAt = time.Now()
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE roles SET name=?, description=?, permissions=?, updated_at=? WHERE id=?`,
		r.Name, r.Description, string(perms), r.UpdatedAt, r.ID)
	if err != nil {
		return fmt.Errorf("update role: %w", err)
	}
	return ensureAffected(res, "update role")
}

func (st *roleStore) List(ctx context.Context) ([]*Role, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, name, description, permissions, created_at, updated_at FROM roles ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list roles: %w", err)
	}
	defer rows.Close()
	var out []*Role
	for rows.Next() {
		r := &Role{}
		var perms string
		if err := rows.Scan(&r.ID, &r.Name, &r.Description, &perms, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan role: %w", err)
		}
		if err := json.Unmarshal([]byte(perms), &r.Permissions); err != nil {
			return nil, fmt.Errorf("parse role permissions: %w", err)
		}
		if r.Permissions == nil {
			r.Permissions = []string{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (st *roleStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM roles WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete role: %w", err)
	}
	return ensureAffected(res, "delete role")
}

// ---- Sessions ----

type sessionStore struct{ s *dbStore }

// sessionListColumns 是会话列表的读取列，刻意不含 data 正文列（P8.6）：列表页只需要
// id/name/state/model/pinned/message_count/title/last_modified，把 MEDIUMTEXT 整篇捞回
// 来再 JSON 反序列化，是一次全表正文扫描——会话一多就是平台上最慢的一条查询。
// 条数与标题来自写入时固化的镜像列，语义见 session.Session.DisplayTitle。
//
// session_index_test.go 会逐列断言这里没有 data，改语句时别把正文列加回来。
const sessionListColumns = `id, user_id, name, cluster_id, namespace, model, state, created_at, last_modified, pinned, message_count, title, mode, pending_first_turn`

// sessionWrite 是一次会话写入的落库载荷。索引列（name/message_count/title）与 data 一律
// 取自同一份脱敏副本，避免可检索列绕过脱敏留下明文；副本只读，不改调用方内存中的会话。
type sessionWrite struct {
	row  *session.Session
	data string
	size int64
}

// newSessionWrite 组装写入载荷并过容量闸门。Create 与两条 Update 路径共用它，因此
// 「超限拒写」不可能只在一条路上生效。
// 超限时载荷照样组装好（便于报错文案引用真实体积），但调用方拿到非 nil 错误就不能落库。
func newSessionWrite(sess *session.Session, limit int64) (sessionWrite, SessionSizeReport, error) {
	redacted := redactSessionForStore(sess)
	count, title := sessionIndexSnapshot(redacted)
	redacted.MessageCount = count
	redacted.Title = title
	data, err := json.Marshal(redacted)
	if err != nil {
		return sessionWrite{}, SessionSizeReport{Limit: limit}, fmt.Errorf("marshal session: %w", err)
	}
	w := sessionWrite{row: redacted, data: string(data), size: int64(len(data))}
	rep, err := evaluateSessionSize(w.size, limit)
	if err != nil {
		return w, rep, err
	}
	return w, rep, nil
}

func (st *sessionStore) Create(ctx context.Context, sess *session.Session) error {
	return insertSession(ctx, st.s.db, sess, st.s.sessionMaxBytes)
}

func insertSession(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, sess *session.Session, maxBytes int64) error {
	now := time.Now()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.LastModified.IsZero() {
		sess.LastModified = now
	}
	w, _, err := newSessionWrite(sess, maxBytes)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO sessions (id, user_id, name, cluster_id, namespace, model, state, data, created_at, last_modified, pinned, message_count, title, data_size, mode, pending_first_turn)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.UserID, w.row.Name, w.row.Cluster, w.row.Namespace, w.row.Model, w.row.State,
		w.data, sess.CreatedAt, sess.LastModified, boolInt(w.row.Pinned), w.row.MessageCount, w.row.Title, w.size, w.row.Mode, boolInt(w.row.PendingFirstTurn))
	return mapErr(err, "create session")
}

func (st *sessionStore) Get(ctx context.Context, id string) (*session.Session, error) {
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var data string
	err = tx.QueryRowContext(ctx, `SELECT data FROM sessions WHERE id = ?`, id).Scan(&data)
	if err != nil {
		return nil, mapErr(err, "get session")
	}
	var sess session.Session
	if err := json.Unmarshal([]byte(data), &sess); err != nil {
		return nil, fmt.Errorf("parse session: %w", err)
	}
	if err := loadChatModelHistory(ctx, tx, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

func (st *sessionStore) Update(ctx context.Context, sess *session.Session) error {
	_, err := st.UpdateSized(ctx, sess)
	return err
}

// UpdateSized 更新会话并回报正文容量（SessionSizeStore）。
//
// 判定、预警日志与拒写都在 updateSession 这条唯一漏斗里，这里只把回报透出来；是否把
// 预警变成用户可见事件由调用方决定（Chat 会额外发一条可读进度，重命名不必）。
func (st *sessionStore) UpdateSized(ctx context.Context, sess *session.Session) (SessionSizeReport, error) {
	var report SessionSizeReport
	err := st.s.withChatTx(ctx, func(tx *sql.Tx) error {
		var err error
		report, err = updateProjectedSession(ctx, tx, st.s.dialect, sess, st.s.sessionMaxBytes)
		return err
	})
	return report, err
}

// updateSession 是会话 UPDATE 语句的唯一出处：非事务入口（Sessions().Update）与事务
// 入口（Tx.UpdateSession）共用同一条语句。两处各写一遍，加列时漏改一边就是静默的数据
// 不一致——列表页读到新值、详情页读到旧值这类问题最难查。
//
// 容量闸门同样挂在这条漏斗上（P8.6）：会话正文有两条写入口（Chat/改名走非事务，将来与
// 对象引用同事务的写入走 Tx），闸门装在语句层面就两条都过不去，装在任一条路上都等于
// 留了个把 MySQL 写成 Data too long 的后门。返回值是本次写入的容量状况；超限时上一层
// 拿到的是包装 ErrSessionTooLarge 的错误，同时得到判定时的 size/limit 便于兜底展示。
func updateSession(ctx context.Context, ex execer, sess *session.Session, limit int64) (SessionSizeReport, error) {
	sess.LastModified = time.Now()
	w, rep, err := newSessionWrite(sess, limit)
	if err != nil {
		return rep, err
	}
	res, err := ex.ExecContext(ctx, `
		UPDATE sessions SET user_id=?, name=?, cluster_id=?, namespace=?, model=?, state=?, data=?, last_modified=?, pinned=?, message_count=?, title=?, data_size=?, mode=?, pending_first_turn=?
		WHERE id=?`,
		sess.UserID, w.row.Name, w.row.Cluster, w.row.Namespace, w.row.Model, w.row.State,
		w.data, sess.LastModified, boolInt(w.row.Pinned), w.row.MessageCount, w.row.Title, w.size, w.row.Mode, boolInt(w.row.PendingFirstTurn), sess.ID)
	if err != nil {
		return rep, fmt.Errorf("update session: %w", err)
	}
	if err := ensureAffected(res, "update session"); err != nil {
		return rep, err
	}
	if rep.Warning {
		slog.Warn("会话正文接近容量上限", "session", sess.ID, "size_bytes", rep.Size,
			"limit_bytes", rep.Limit, "percent", sessionMemoryWarningPercent)
	}
	return rep, nil
}

// List 只取索引列，不读正文（P8.6）：返回的会话 Messages 为空，条数与标题来自镜像列。
// 需要正文的调用方必须按 id 走 Get，别把这里当「能拿到完整会话」的入口。
func (st *sessionStore) List(ctx context.Context) ([]*session.Session, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT `+sessionListColumns+` FROM sessions ORDER BY last_modified DESC`)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []*session.Session
	for rows.Next() {
		var (
			sess         session.Session
			pinned       int
			messageCount int
			pending      int
		)
		if err := rows.Scan(&sess.ID, &sess.UserID, &sess.Name, &sess.Cluster, &sess.Namespace,
			&sess.Model, &sess.State, &sess.CreatedAt, &sess.LastModified,
			&pinned, &messageCount, &sess.Title, &sess.Mode, &pending); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		sess.Pinned = pinned != 0
		sess.MessageCount = messageCount
		sess.PendingFirstTurn = pending != 0
		out = append(out, &sess)
	}
	return out, rows.Err()
}

// Delete 删除会话并一并清掉它的 Turn/Step 记录（P8.0 / ADR-046：删除即终态）。
//
// 只删 sessions 行是不够的：Turn 的 input/output 与 Step 的 params/result 同样能
// 拼回已删会话的正文，平台上删掉的会话若内容仍可按 session_id 查出来，等于「删除」
// 不成立。表间没有外键（SQLite/MySQL 共用同一套建表语句，不依赖级联），所以级联必须
// 在这里显式做，并放进同一事务，避免两步之间失败留下半删状态。
//
// audit_events 刻意不删：审计必须活过会话删除（AGENTS.md 审计留存），二者职责不同。
func (st *sessionStore) Delete(ctx context.Context, id string) error {
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	deleted, err := deleteSessionRowsTx(ctx, tx, id, time.Now().UTC())
	if err != nil {
		return err
	}
	if !deleted {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// ---- Audit ----

type auditStore struct{ s *dbStore }

// auditSelectColumns 是 audit_events 的读取列（顺序与 scanAudit 一致）。
const auditSelectColumns = `id, timestamp, request_id, session_id, turn_id, step_id,
		user_id, cluster_id, action, payload, event_type, resource_kind, resource_name,
		operation, risk, decision, approval_id, grant_id, match_reason,
		parameter_summary, result_summary, status`

// maxAuditSummary 是摘要列的字符上限：MySQL 侧 parameter_summary/result_summary
// 是 VARCHAR(1024)，超写会被严格模式拒绝，因此写入前统一截断。
const maxAuditSummary = 1024

// auditSummary 归一化摘要列：先按敏感键名脱敏，再按上限截断。
func auditSummary(s string) string {
	s = redactJSONPayload(s)
	r := []rune(s)
	if len(r) <= maxAuditSummary {
		return s
	}
	return string(r[:maxAuditSummary-1]) + "…"
}

// scanAudit 扫描一行审计记录（Get/List 共用）。
func scanAudit(row interface{ Scan(...any) error }) (*AuditEvent, error) {
	e := &AuditEvent{}
	err := row.Scan(&e.ID, &e.Timestamp, &e.RequestID, &e.SessionID, &e.TurnID, &e.StepID,
		&e.UserID, &e.ClusterID, &e.Action, &e.Payload, &e.EventType, &e.ResourceKind,
		&e.ResourceName, &e.Operation, &e.Risk, &e.Decision, &e.ApprovalID, &e.GrantID,
		&e.MatchReason, &e.ParameterSummary, &e.ResultSummary, &e.Status)
	if err != nil {
		return nil, err
	}
	return e, nil
}

// Write 落一条审计事件。EventType 缺省时由 Action 推导；payload 与两个摘要列
// 在写库前脱敏，确保 Secret 值 / kubeconfig / API Key 明文永不入库（AGENTS.md）。
func (st *auditStore) Write(ctx context.Context, e *AuditEvent) error {
	return writeAuditEvent(ctx, st.s.db, e)
}

func writeAuditEvent(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, e *AuditEvent) error {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now()
	}
	if e.EventType == "" {
		e.EventType = EventTypeForAction(e.Action)
	}
	payload := redactJSONPayload(e.Payload)
	e.Payload = payload
	res, err := db.ExecContext(ctx, `
		INSERT INTO audit_events (timestamp, request_id, session_id, turn_id, step_id,
			user_id, cluster_id, action, payload, event_type, resource_kind, resource_name,
			operation, risk, decision, approval_id, grant_id, match_reason,
			parameter_summary, result_summary, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.Timestamp, e.RequestID, e.SessionID, e.TurnID, e.StepID, e.UserID, e.ClusterID,
		e.Action, payload, e.EventType, e.ResourceKind, e.ResourceName, e.Operation,
		e.Risk, e.Decision, e.ApprovalID, e.GrantID, e.MatchReason,
		auditSummary(e.ParameterSummary), auditSummary(e.ResultSummary), e.Status)
	if err != nil {
		return fmt.Errorf("write audit event: %w", err)
	}
	// 回写自增主键与归一化后的字段，便于调用方直接引用（失败不影响写入）。
	if id, err := res.LastInsertId(); err == nil {
		e.ID = id
	}
	e.ParameterSummary = auditSummary(e.ParameterSummary)
	e.ResultSummary = auditSummary(e.ResultSummary)
	return nil
}

func (st *auditStore) Get(ctx context.Context, id int64) (*AuditEvent, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT `+auditSelectColumns+`
		FROM audit_events WHERE id = ?`, id)
	e, err := scanAudit(row)
	if err != nil {
		return nil, mapErr(err, "get audit event")
	}
	return e, nil
}

func (st *auditStore) List(ctx context.Context) ([]*AuditEvent, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT `+auditSelectColumns+`
		FROM audit_events ORDER BY timestamp DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list audit events: %w", err)
	}
	defer rows.Close()
	var out []*AuditEvent
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return nil, fmt.Errorf("scan audit event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---- Settings ----

// settings 表列名清单。sensitive 在 MySQL 8.0 是保留字，裸写会让 SQL 直接 1064
// （真机 MySQL 8.0.36 验证过），统一用反引号包裹：MySQL 原生支持，SQLite 也为兼容
// MySQL 接受反引号标识符。读写共用这一份清单，避免某条语句漏引。
const (
	settingsSensitiveCol = "`sensitive`"
	settingsColumns      = "group_name, key_name, value, " + settingsSensitiveCol + ", created_at, updated_at"
)

type settingsStore struct{ s *dbStore }

func (st *settingsStore) Set(ctx context.Context, set *Settings) error {
	now := time.Now()
	if set.CreatedAt.IsZero() {
		set.CreatedAt = now
	}
	set.UpdatedAt = now
	_, err := st.s.db.ExecContext(ctx, st.s.dialect.upsert("settings",
		[]string{"group_name", "key_name", "value", settingsSensitiveCol, "created_at", "updated_at"},
		[]string{"group_name", "key_name"},
		[]string{"value", settingsSensitiveCol, "updated_at"}),
		set.Group, set.Key, set.Value, boolInt(set.Sensitive), set.CreatedAt, set.UpdatedAt)
	return mapErr(err, "set setting")
}

func (st *settingsStore) Get(ctx context.Context, group, key string) (*Settings, error) {
	set := &Settings{}
	var sensitive int
	err := st.s.db.QueryRowContext(ctx, "SELECT "+settingsColumns+
		" FROM settings WHERE group_name=? AND key_name=?", group, key).
		Scan(&set.Group, &set.Key, &set.Value, &sensitive, &set.CreatedAt, &set.UpdatedAt)
	if err != nil {
		return nil, mapErr(err, "get setting")
	}
	set.Sensitive = sensitive != 0
	return set, nil
}

func (st *settingsStore) CompareAndSet(ctx context.Context, set *Settings, previous string) (bool, error) {
	if previous == "" {
		now := time.Now()
		_, err := st.s.db.ExecContext(ctx, "INSERT INTO settings ("+settingsColumns+") VALUES (?,?,?,?,?,?)",
			set.Group, set.Key, set.Value, boolInt(set.Sensitive), now, now)
		return err == nil, mapErr(err, "create setting")
	}
	result, err := st.s.db.ExecContext(ctx, "UPDATE settings SET value=?, "+settingsSensitiveCol+"=?, updated_at=? WHERE group_name=? AND key_name=? AND value=?",
		set.Value, boolInt(set.Sensitive), time.Now(), set.Group, set.Key, previous)
	if err != nil {
		return false, mapErr(err, "compare and set setting")
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (st *settingsStore) ListByGroup(ctx context.Context, group string) ([]*Settings, error) {
	rows, err := st.s.db.QueryContext(ctx, "SELECT "+settingsColumns+
		" FROM settings WHERE group_name=? ORDER BY key_name", group)
	if err != nil {
		return nil, fmt.Errorf("list settings: %w", err)
	}
	defer rows.Close()
	var out []*Settings
	for rows.Next() {
		set := &Settings{}
		var sensitive int
		if err := rows.Scan(&set.Group, &set.Key, &set.Value, &sensitive, &set.CreatedAt, &set.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan setting: %w", err)
		}
		set.Sensitive = sensitive != 0
		out = append(out, set)
	}
	return out, rows.Err()
}

func (st *settingsStore) Delete(ctx context.Context, group, key string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM settings WHERE group_name=? AND key_name=?`, group, key)
	if err != nil {
		return fmt.Errorf("delete setting: %w", err)
	}
	return ensureAffected(res, "delete setting")
}

// ---- Skills ----

type skillStore struct{ s *dbStore }

// RecordEnabledHit updates counters without rewriting the Skill or its enabled state.
func (st *skillStore) RecordEnabledHit(ctx context.Context, name string, now time.Time) error {
	_, err := st.s.db.ExecContext(ctx, `UPDATE skills SET hit_count=hit_count+1, last_hit=?, updated_at=? WHERE name=? AND enabled=1`, now, now, name)
	return err
}

func (st *skillStore) Upsert(ctx context.Context, sk *Skill) error {
	now := time.Now()
	if sk.CreatedAt.IsZero() {
		sk.CreatedAt = now
	}
	sk.UpdatedAt = now
	spec, err := json.Marshal(sk.Spec)
	if err != nil {
		return fmt.Errorf("marshal skill spec: %w", err)
	}
	_, err = st.s.db.ExecContext(ctx, st.s.dialect.upsert("skills",
		[]string{"name", "spec", "source", "enabled", "validation_status", "hit_count",
			"last_hit", "last_validation", "created_at", "updated_at"},
		[]string{"name"},
		[]string{"spec", "source", "enabled", "validation_status", "hit_count",
			"last_hit", "last_validation", "updated_at"}),
		sk.Name, string(spec), sk.Source, boolInt(sk.Enabled), sk.ValidationStatus,
		sk.HitCount, nilTime(sk.LastHit), nilTime(sk.LastValidation), sk.CreatedAt, sk.UpdatedAt)
	return mapErr(err, "upsert skill")
}

func scanSkill(scanner interface{ Scan(...any) error }) (*Skill, error) {
	sk := &Skill{}
	var spec string
	var enabled int
	if err := scanner.Scan(&sk.Name, &spec, &sk.Source, &enabled, &sk.ValidationStatus,
		&sk.HitCount, &sk.LastHit, &sk.LastValidation, &sk.CreatedAt, &sk.UpdatedAt); err != nil {
		return nil, err
	}
	sk.Enabled = enabled != 0
	if err := json.Unmarshal([]byte(spec), &sk.Spec); err != nil {
		return nil, fmt.Errorf("parse skill spec: %w", err)
	}
	return sk, nil
}

func (st *skillStore) Get(ctx context.Context, name string) (*Skill, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT name, spec, source, enabled, validation_status, hit_count, last_hit, last_validation, created_at, updated_at
		FROM skills WHERE name = ?`, name)
	sk, err := scanSkill(row)
	if err != nil {
		return nil, mapErr(err, "get skill")
	}
	return sk, nil
}

func (st *skillStore) List(ctx context.Context) ([]*Skill, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT name, spec, source, enabled, validation_status, hit_count, last_hit, last_validation, created_at, updated_at
		FROM skills ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	defer rows.Close()
	var out []*Skill
	for rows.Next() {
		if sk, err := scanSkill(rows); err != nil {
			return nil, fmt.Errorf("scan skill: %w", err)
		} else {
			out = append(out, sk)
		}
	}
	return out, rows.Err()
}

func (st *skillStore) Delete(ctx context.Context, name string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM skills WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("delete skill: %w", err)
	}
	return ensureAffected(res, "delete skill")
}

// ---- Approvals ----

type approvalStore struct{ s *dbStore }

func scanApproval(scanner interface{ Scan(...any) error }) (*Approval, error) {
	a := &Approval{}
	if err := scanner.Scan(&a.ID, &a.SessionID, &a.TurnID, &a.ClusterID, &a.Tool, &a.Resource, &a.Params,
		&a.RiskLevel, &a.Mode, &a.Status, &a.Decision, &a.MatchReason, &a.GrantID, &a.CreatedAt, &a.DecidedAt); err != nil {
		return nil, err
	}
	return a, nil
}

func (st *approvalStore) Create(ctx context.Context, a *Approval) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	params := redactJSONPayload(a.Params)
	_, err := st.s.db.ExecContext(ctx, `
		INSERT INTO approvals (id, session_id, turn_id, cluster_id, tool, resource, params,
			risk_level, mode, status, decision, match_reason, grant_id, created_at, decided_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.SessionID, a.TurnID, a.ClusterID, a.Tool, a.Resource, params,
		a.RiskLevel, a.Mode, a.Status, a.Decision, a.MatchReason, a.GrantID, a.CreatedAt, nilTime(a.DecidedAt))
	return mapErr(err, "create approval")
}

func (st *approvalStore) Get(ctx context.Context, id string) (*Approval, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, session_id, turn_id, cluster_id, tool, resource, params,
			risk_level, mode, status, decision, match_reason, grant_id, created_at, decided_at
		FROM approvals WHERE id = ?`, id)
	a, err := scanApproval(row)
	if err != nil {
		return nil, mapErr(err, "get approval")
	}
	return a, nil
}

func (st *approvalStore) Update(ctx context.Context, a *Approval) error {
	params := redactJSONPayload(a.Params)
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE approvals SET session_id=?, turn_id=?, cluster_id=?, tool=?, resource=?, params=?,
			risk_level=?, mode=?, status=?, decision=?, match_reason=?, grant_id=?, decided_at=?
		WHERE id=?`,
		a.SessionID, a.TurnID, a.ClusterID, a.Tool, a.Resource, params,
		a.RiskLevel, a.Mode, a.Status, a.Decision, a.MatchReason, a.GrantID, nilTime(a.DecidedAt), a.ID)
	if err != nil {
		return fmt.Errorf("update approval: %w", err)
	}
	return ensureAffected(res, "update approval")
}

func (st *approvalStore) List(ctx context.Context) ([]*Approval, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, session_id, turn_id, cluster_id, tool, resource, params,
			risk_level, mode, status, decision, match_reason, grant_id, created_at, decided_at
		FROM approvals ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list approvals: %w", err)
	}
	defer rows.Close()
	var out []*Approval
	for rows.Next() {
		if a, err := scanApproval(rows); err != nil {
			return nil, fmt.Errorf("scan approval: %w", err)
		} else {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

func (st *approvalStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM approvals WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete approval: %w", err)
	}
	return ensureAffected(res, "delete approval")
}

// ---- Memories ----

type memoryStore struct{ s *dbStore }

func (st *memoryStore) Create(ctx context.Context, m *Memory) error {
	now := time.Now()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = now
	}
	_, err := st.s.db.ExecContext(ctx, `
		INSERT INTO memories (id, user_id, scope, namespace, cluster_id, content, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.UserID, m.Scope, m.Namespace, m.ClusterID, m.Content, m.CreatedAt, m.UpdatedAt)
	return mapErr(err, "create memory")
}

func scanMemory(scanner interface{ Scan(...any) error }) (*Memory, error) {
	m := &Memory{}
	if err := scanner.Scan(&m.ID, &m.UserID, &m.Scope, &m.Namespace, &m.ClusterID, &m.Content,
		&m.CreatedAt, &m.UpdatedAt); err != nil {
		return nil, err
	}
	return m, nil
}

func (st *memoryStore) Get(ctx context.Context, id string) (*Memory, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, user_id, scope, namespace, cluster_id, content, created_at, updated_at
		FROM memories WHERE id = ?`, id)
	m, err := scanMemory(row)
	if err != nil {
		return nil, mapErr(err, "get memory")
	}
	return m, nil
}

func (st *memoryStore) Update(ctx context.Context, m *Memory) error {
	m.UpdatedAt = time.Now()
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE memories SET user_id=?, scope=?, namespace=?, cluster_id=?, content=?, updated_at=?
		WHERE id=?`,
		m.UserID, m.Scope, m.Namespace, m.ClusterID, m.Content, m.UpdatedAt, m.ID)
	if err != nil {
		return fmt.Errorf("update memory: %w", err)
	}
	return ensureAffected(res, "update memory")
}

func (st *memoryStore) List(ctx context.Context) ([]*Memory, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, user_id, scope, namespace, cluster_id, content, created_at, updated_at
		FROM memories ORDER BY updated_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list memories: %w", err)
	}
	defer rows.Close()
	var out []*Memory
	for rows.Next() {
		if m, err := scanMemory(rows); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		} else {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (st *memoryStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete memory: %w", err)
	}
	return ensureAffected(res, "delete memory")
}

// ---- Retention ----

type retentionStore struct{ s *dbStore }

func (st *retentionStore) Upsert(ctx context.Context, p *RetentionPolicy) error {
	p.UpdatedAt = time.Now()
	_, err := st.s.db.ExecContext(ctx, st.s.dialect.upsert("retention_policies",
		[]string{"name", "enabled", "retention_days", "max_count", "cleanup_mode", "updated_at"},
		[]string{"name"},
		[]string{"enabled", "retention_days", "max_count", "cleanup_mode", "updated_at"}),
		p.Name, boolInt(p.Enabled), p.RetentionDays, p.MaxCount, p.CleanupMode, p.UpdatedAt)
	return mapErr(err, "upsert retention policy")
}

func scanRetention(scanner interface{ Scan(...any) error }) (*RetentionPolicy, error) {
	p := &RetentionPolicy{}
	var enabled int
	if err := scanner.Scan(&p.Name, &enabled, &p.RetentionDays, &p.MaxCount, &p.CleanupMode, &p.UpdatedAt); err != nil {
		return nil, err
	}
	p.Enabled = enabled != 0
	return p, nil
}

func (st *retentionStore) Get(ctx context.Context, name string) (*RetentionPolicy, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT name, enabled, retention_days, max_count, cleanup_mode, updated_at
		FROM retention_policies WHERE name = ?`, name)
	p, err := scanRetention(row)
	if err != nil {
		return nil, mapErr(err, "get retention policy")
	}
	return p, nil
}

func (st *retentionStore) List(ctx context.Context) ([]*RetentionPolicy, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT name, enabled, retention_days, max_count, cleanup_mode, updated_at
		FROM retention_policies ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list retention policies: %w", err)
	}
	defer rows.Close()
	var out []*RetentionPolicy
	for rows.Next() {
		if p, err := scanRetention(rows); err != nil {
			return nil, fmt.Errorf("scan retention policy: %w", err)
		} else {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

func (st *retentionStore) Delete(ctx context.Context, name string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM retention_policies WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("delete retention policy: %w", err)
	}
	return ensureAffected(res, "delete retention policy")
}

// ---- Authz Grants ----

type authzGrantStore struct{ s *dbStore }

// authzGrantInsertColumns 是 authz_grants 的写路径列清单。
// 提取为变量供必填列覆盖门禁引用：MySQL 长文本列不能带 DEFAULT，
// 渲染为 NOT NULL 的列若被 INSERT 省略，整条语句 Error 1364 失败。
var authzGrantInsertColumns = []string{
	"id", "principal_type", "principal_id", "cluster_id", "target_type", "host_id",
	"scope_type", "resource_profile", "namespaces", "permissions",
	"expires_at", "created_by", "created_at", "updated_at",
}

func (st *authzGrantStore) Create(ctx context.Context, g *AuthzGrant) error {
	return createAuthzGrant(ctx, st.s.db, g)
}

func createAuthzGrant(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, g *AuthzGrant) error {
	if g.TargetType == "" {
		g.TargetType = GrantTargetCluster
	}
	now := time.Now()
	if g.CreatedAt.IsZero() {
		g.CreatedAt = now
	}
	if g.UpdatedAt.IsZero() {
		g.UpdatedAt = now
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO authz_grants
			(`+strings.Join(authzGrantInsertColumns, ", ")+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.PrincipalType, g.PrincipalID, g.ClusterID, g.TargetType, g.HostID, g.ScopeType, g.ResourceProfile, g.Namespaces, g.Permissions,
		nilTime(g.ExpiresAt), g.CreatedBy, g.CreatedAt, g.UpdatedAt)
	return mapErr(err, "create authz grant")
}

func scanAuthzGrant(scanner interface{ Scan(...any) error }) (*AuthzGrant, error) {
	g := &AuthzGrant{}
	var expires sql.NullTime
	if err := scanner.Scan(&g.ID, &g.PrincipalType, &g.PrincipalID, &g.ClusterID, &g.TargetType, &g.HostID, &g.ScopeType, &g.ResourceProfile,
		&g.Namespaces, &g.Permissions, &expires, &g.CreatedBy, &g.CreatedAt, &g.UpdatedAt); err != nil {
		return nil, err
	}
	if expires.Valid {
		g.ExpiresAt = &expires.Time
	}
	if g.TargetType == "" {
		g.TargetType = GrantTargetCluster
	}
	return g, nil
}

func (st *authzGrantStore) Get(ctx context.Context, id string) (*AuthzGrant, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, principal_type, principal_id, cluster_id, target_type, host_id, scope_type, resource_profile, namespaces, permissions, expires_at, created_by, created_at, updated_at
		FROM authz_grants WHERE id = ?`, id)
	g, err := scanAuthzGrant(row)
	if err != nil {
		return nil, mapErr(err, "get authz grant")
	}
	return g, nil
}

func (st *authzGrantStore) Update(ctx context.Context, g *AuthzGrant) error {
	if g.TargetType == "" {
		g.TargetType = GrantTargetCluster
	}
	g.UpdatedAt = time.Now()
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE authz_grants SET principal_type=?, principal_id=?, cluster_id=?, target_type=?, host_id=?, scope_type=?, resource_profile=?, namespaces=?, permissions=?, expires_at=?, created_by=?, updated_at=?
		WHERE id=?`,
		g.PrincipalType, g.PrincipalID, g.ClusterID, g.TargetType, g.HostID, g.ScopeType, g.ResourceProfile, g.Namespaces, g.Permissions,
		nilTime(g.ExpiresAt), g.CreatedBy, g.UpdatedAt, g.ID)
	if err != nil {
		return fmt.Errorf("update authz grant: %w", err)
	}
	return ensureAffected(res, "update authz grant")
}

func (st *authzGrantStore) List(ctx context.Context) ([]*AuthzGrant, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, principal_type, principal_id, cluster_id, target_type, host_id, scope_type, resource_profile, namespaces, permissions, expires_at, created_by, created_at, updated_at
		FROM authz_grants ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("list authz grants: %w", err)
	}
	defer rows.Close()
	var out []*AuthzGrant
	for rows.Next() {
		if g, err := scanAuthzGrant(rows); err != nil {
			return nil, fmt.Errorf("scan authz grant: %w", err)
		} else {
			out = append(out, g)
		}
	}
	return out, rows.Err()
}

func (st *authzGrantStore) ListByPrincipal(ctx context.Context, principalType, principalID string) ([]*AuthzGrant, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, principal_type, principal_id, cluster_id, target_type, host_id, scope_type, resource_profile, namespaces, permissions, expires_at, created_by, created_at, updated_at
		FROM authz_grants WHERE principal_type=? AND principal_id=? ORDER BY created_at`, principalType, principalID)
	if err != nil {
		return nil, fmt.Errorf("list authz grants by principal: %w", err)
	}
	defer rows.Close()
	var out []*AuthzGrant
	for rows.Next() {
		if g, err := scanAuthzGrant(rows); err != nil {
			return nil, fmt.Errorf("scan authz grant: %w", err)
		} else {
			out = append(out, g)
		}
	}
	return out, rows.Err()
}

func (st *authzGrantStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM authz_grants WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete authz grant: %w", err)
	}
	return ensureAffected(res, "delete authz grant")
}

// ---- API Tokens ----

type apiTokenStore struct{ s *dbStore }

func (st *apiTokenStore) Create(ctx context.Context, t *ApiToken) error {
	now := time.Now()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	if t.UpdatedAt.IsZero() {
		t.UpdatedAt = now
	}
	_, err := st.s.db.ExecContext(ctx, `
		INSERT INTO api_tokens (id, user_id, name, token_hash, expires_at, status, last_used_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Name, t.TokenHash, nilTime(t.ExpiresAt), t.Status,
		nilTime(t.LastUsedAt), t.CreatedAt, t.UpdatedAt)
	return mapErr(err, "create api token")
}

func scanApiToken(scanner interface{ Scan(...any) error }) (*ApiToken, error) {
	t := &ApiToken{}
	var expires, lastUsed sql.NullTime
	if err := scanner.Scan(&t.ID, &t.UserID, &t.Name, &t.TokenHash, &expires,
		&t.Status, &lastUsed, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return nil, err
	}
	if expires.Valid {
		t.ExpiresAt = &expires.Time
	}
	if lastUsed.Valid {
		t.LastUsedAt = &lastUsed.Time
	}
	return t, nil
}

func (st *apiTokenStore) Get(ctx context.Context, id string) (*ApiToken, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, user_id, name, token_hash, expires_at, status, last_used_at, created_at, updated_at
		FROM api_tokens WHERE id = ?`, id)
	t, err := scanApiToken(row)
	if err != nil {
		return nil, mapErr(err, "get api token")
	}
	return t, nil
}

func (st *apiTokenStore) ListByUser(ctx context.Context, userID string) ([]*ApiToken, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, user_id, name, token_hash, expires_at, status, last_used_at, created_at, updated_at
		FROM api_tokens WHERE user_id = ? ORDER BY created_at`, userID)
	if err != nil {
		return nil, fmt.Errorf("list api tokens: %w", err)
	}
	defer rows.Close()
	var out []*ApiToken
	for rows.Next() {
		if t, err := scanApiToken(rows); err != nil {
			return nil, fmt.Errorf("scan api token: %w", err)
		} else {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (st *apiTokenStore) Update(ctx context.Context, t *ApiToken) error {
	t.UpdatedAt = time.Now()
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE api_tokens SET user_id=?, name=?, token_hash=?, expires_at=?, status=?, last_used_at=?, updated_at=?
		WHERE id=?`,
		t.UserID, t.Name, t.TokenHash, nilTime(t.ExpiresAt), t.Status,
		nilTime(t.LastUsedAt), t.UpdatedAt, t.ID)
	if err != nil {
		return fmt.Errorf("update api token: %w", err)
	}
	return ensureAffected(res, "update api token")
}

func (st *apiTokenStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete api token: %w", err)
	}
	return ensureAffected(res, "delete api token")
}

// ---- Clusters ----

type clusterStore struct{ s *dbStore }

func (st *clusterStore) Create(ctx context.Context, c *Cluster) error {
	now := time.Now()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}
	_, err := st.s.db.ExecContext(ctx, `
		INSERT INTO clusters (id, name, context, server, version, status, identity, checked_at, check_summary, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.Context, c.Server, c.Version, c.Status, c.Identity,
		nilTime(c.CheckedAt), c.CheckSummary, c.CreatedAt, c.UpdatedAt)
	return mapErr(err, "create cluster")
}

func scanCluster(scanner interface{ Scan(...any) error }) (*Cluster, error) {
	c := &Cluster{}
	if err := scanner.Scan(&c.ID, &c.Name, &c.Context, &c.Server, &c.Version, &c.Status,
		&c.Identity, &c.CheckedAt, &c.CheckSummary, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return c, nil
}

func (st *clusterStore) Get(ctx context.Context, id string) (*Cluster, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, name, context, server, version, status, identity, checked_at, check_summary,
			created_at, updated_at
		FROM clusters WHERE id = ?`, id)
	c, err := scanCluster(row)
	if err != nil {
		return nil, mapErr(err, "get cluster")
	}
	return c, nil
}

func (st *clusterStore) Update(ctx context.Context, c *Cluster) error {
	c.UpdatedAt = time.Now()
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE clusters SET name=?, context=?, server=?, version=?, status=?, identity=?,
			checked_at=?, check_summary=?, updated_at=? WHERE id=?`,
		c.Name, c.Context, c.Server, c.Version, c.Status, c.Identity,
		nilTime(c.CheckedAt), c.CheckSummary, c.UpdatedAt, c.ID)
	if err != nil {
		return fmt.Errorf("update cluster: %w", err)
	}
	return ensureAffected(res, "update cluster")
}

func (st *clusterStore) UpdateClusterCheck(ctx context.Context, c *Cluster, credentialID, credentialSecret string) error {
	comparison := "CAST(kubeconfig_secret AS BLOB)=CAST(? AS BLOB)"
	if st.s.dialect.name() == "mysql" {
		comparison = "BINARY kubeconfig_secret=BINARY ?"
	}
	res, err := st.s.db.ExecContext(ctx, `UPDATE clusters SET version=?, status=?, checked_at=?, check_summary=?, updated_at=?
		WHERE id=? AND EXISTS (SELECT 1 FROM credentials WHERE id=? AND cluster_id=? AND `+comparison+`)`,
		c.Version, c.Status, nilTime(c.CheckedAt), c.CheckSummary, c.UpdatedAt, c.ID, credentialID, c.ID, credentialSecret)
	if err != nil {
		return fmt.Errorf("update cluster check: %w", err)
	}
	return ensureAffected(res, "cluster credential changed during check")
}

func (st *clusterStore) List(ctx context.Context) ([]*Cluster, error) {
	rows, err := st.s.db.QueryContext(ctx, `
		SELECT id, name, context, server, version, status, identity, checked_at, check_summary,
			created_at, updated_at FROM clusters ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list clusters: %w", err)
	}
	defer rows.Close()
	var out []*Cluster
	for rows.Next() {
		if c, err := scanCluster(rows); err != nil {
			return nil, fmt.Errorf("scan cluster: %w", err)
		} else {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

func (st *clusterStore) Delete(ctx context.Context, id string) error {
	st.s.userSecurity.Lock()
	defer st.s.userSecurity.Unlock()
	tx, err := st.s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE users SET binding_revision=binding_revision+1
  WHERE id IN (SELECT user_id FROM cluster_role_bindings WHERE cluster_id=?)`, id); err != nil {
		return err
	}
	if err = revokeDelegations(ctx, tx, "cluster_id=?", id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM cluster_role_bindings WHERE cluster_id=?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM clusters WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete cluster: %w", err)
	}
	if err = ensureAffected(res, "delete cluster"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM access_catalog WHERE cluster_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- Credentials ----

type credentialStore struct{ s *dbStore }

func scanCredential(scanner interface{ Scan(...any) error }) (*Credential, error) {
	c := &Credential{}
	if err := scanner.Scan(&c.ID, &c.ClusterID, &c.KubeconfigSecret, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return c, nil
}

func (st *credentialStore) Create(ctx context.Context, c *Credential) error {
	now := time.Now()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}
	_, err := st.s.db.ExecContext(ctx, `
		INSERT INTO credentials (id, cluster_id, kubeconfig_secret, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`,
		c.ID, c.ClusterID, c.KubeconfigSecret, c.CreatedAt, c.UpdatedAt)
	return mapErr(err, "create credential")
}

func (st *credentialStore) Get(ctx context.Context, id string) (*Credential, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, cluster_id, kubeconfig_secret, created_at, updated_at FROM credentials WHERE id = ?`, id)
	c, err := scanCredential(row)
	if err != nil {
		return nil, mapErr(err, "get credential")
	}
	return c, nil
}

func (st *credentialStore) GetByCluster(ctx context.Context, clusterID string) (*Credential, error) {
	row := st.s.db.QueryRowContext(ctx, `
		SELECT id, cluster_id, kubeconfig_secret, created_at, updated_at FROM credentials WHERE cluster_id = ?`, clusterID)
	c, err := scanCredential(row)
	if err != nil {
		return nil, mapErr(err, "get credential by cluster")
	}
	return c, nil
}

func (st *credentialStore) Update(ctx context.Context, c *Credential) error {
	c.UpdatedAt = time.Now()
	res, err := st.s.db.ExecContext(ctx, `
		UPDATE credentials SET cluster_id=?, kubeconfig_secret=?, updated_at=? WHERE id=?`,
		c.ClusterID, c.KubeconfigSecret, c.UpdatedAt, c.ID)
	if err != nil {
		return fmt.Errorf("update credential: %w", err)
	}
	return ensureAffected(res, "update credential")
}

// RotateClusterCredential 在同一事务内更新凭据密文与集群元数据（P12.3）。
// 调用方必须在事务外完成候选凭据连测与身份核对；这里只负责原子落库。
func (st *credentialStore) RotateClusterCredential(ctx context.Context, c *Cluster, cred *Credential) error {
	if c == nil || cred == nil || c.ID == "" || cred.ID == "" || cred.ClusterID != c.ID {
		return fmt.Errorf("rotate cluster credential: invalid cluster or credential reference")
	}
	now := time.Now()
	c.UpdatedAt = now
	cred.UpdatedAt = now
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("rotate cluster credential: begin tx: %w", err)
	}
	rollback := func(cause error) error {
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("%w (rollback failed: %v)", cause, rbErr)
		}
		return cause
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE credentials SET kubeconfig_secret=?, updated_at=? WHERE id=? AND cluster_id=?`,
		cred.KubeconfigSecret, cred.UpdatedAt, cred.ID, cred.ClusterID)
	if err != nil {
		return rollback(fmt.Errorf("rotate credential: %w", err))
	}
	if err := ensureAffected(res, "rotate credential"); err != nil {
		return rollback(err)
	}
	res, err = tx.ExecContext(ctx, `
		UPDATE clusters SET name=?, context=?, server=?, version=?, status=?, identity=?,
			checked_at=?, check_summary=?, updated_at=? WHERE id=?`,
		c.Name, c.Context, c.Server, c.Version, c.Status, c.Identity,
		nilTime(c.CheckedAt), c.CheckSummary, c.UpdatedAt, c.ID)
	if err != nil {
		return rollback(fmt.Errorf("rotate cluster metadata: %w", err))
	}
	if err := ensureAffected(res, "rotate cluster metadata"); err != nil {
		return rollback(err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("rotate cluster credential: commit: %w", err)
	}
	return nil
}

func (st *credentialStore) Delete(ctx context.Context, id string) error {
	res, err := st.s.db.ExecContext(ctx, `DELETE FROM credentials WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete credential: %w", err)
	}
	return ensureAffected(res, "delete credential")
}
