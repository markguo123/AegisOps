// Package auth 提供四期平台化的产品内用户认证（P1.5）：
// argon2id 密码哈希、内存 Session Token、/auth/login|logout|me 的业务逻辑。
// 安全约定（AGENTS.md）：密码与 Token 永不写入日志；读取 Secret 内容值仍为红线。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/k8s-ai/k8s-ai/internal/permission"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// 默认角色名：平台只开放 user / operator / admin 三角色。
const (
	RoleAdmin = "admin"
	RoleUser  = "user"

	// DefaultAdminUsername 首次初始化时创建的超级管理员用户名。
	DefaultAdminUsername = "admin"
	// SessionTTL 单个登录会话的有效期。
	SessionTTL = 8 * time.Hour

	argonMemory  = 64 * 1024 // 64 MiB，argon2id 推荐下限
	argonTime    = 3
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

// 认证错误（对外统一为 invalid credentials，避免泄漏用户是否存在）。
var (
	ErrInvalidCredentials = errors.New("auth: invalid credentials")
	ErrInvalidToken       = errors.New("auth: invalid session token")
	ErrTokenExpired       = errors.New("auth: session token expired")
)

// Session 是一次登录得到的会话令牌。
type Session struct {
	Token     string      `json:"token"`
	UserID    string      `json:"userId"`
	User      *store.User `json:"user"`
	CreatedAt time.Time   `json:"createdAt"`
	ExpiresAt time.Time   `json:"expiresAt"`
}

type sessionEntry struct {
	source     string
	lastActive time.Time
	userID     string
	version    int64
	createdAt  time.Time
	expiresAt  time.Time
}

// Service 是用户认证应用服务。
type Service struct {
	users    store.UserStore
	roles    store.RoleStore
	sessions store.WebSessionStore
	now      func() time.Time
	mu       sync.Mutex
	tokens   map[string]sessionEntry
}

// New 创建认证服务（依赖 P1.2 的 User/Role Store）。当 Store 提供持久会话索引时，
// Token 索引落库以支持跨 API 副本与独立 Gateway 的原会话复核；否则退回进程内索引。
func New(users store.UserStore, roles store.RoleStore) *Service {
	s := &Service{
		users:  users,
		roles:  roles,
		now:    time.Now,
		tokens: map[string]sessionEntry{},
	}
	if provider, ok := users.(interface{ WebSessions() store.WebSessionStore }); ok {
		s.sessions = provider.WebSessions()
	}
	return s
}

// Authenticate 校验用户名与密码，成功返回用户，失败统一返回 ErrInvalidCredentials。
func (s *Service) Authenticate(ctx context.Context, username, password string) (*store.User, error) {
	if username == "" || password == "" {
		return nil, ErrInvalidCredentials
	}
	u, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		return nil, ErrInvalidCredentials
	}
	if u.Status != "" && u.Status != "active" {
		return nil, ErrInvalidCredentials
	}
	ok, err := verifyPassword(u.PasswordHash, password)
	if err != nil || !ok {
		return nil, ErrInvalidCredentials
	}
	return u, nil
}

// Login 校验凭据并签发会话 Token。
func (s *Service) Login(ctx context.Context, username, password string) (*Session, error) {
	u, err := s.Authenticate(ctx, username, password)
	if err != nil {
		return nil, err
	}
	return s.issue(ctx, u, "local", s.now().Add(SessionTTL))
}

func (s *Service) issue(ctx context.Context, u *store.User, source string, expires time.Time) (*Session, error) {
	if u.Status != "active" || !s.now().Before(expires) {
		return nil, ErrInvalidCredentials
	}
	now := s.now().UTC()
	expires = expires.UTC()
	token := newSecretToken()
	hash := tokenHash(token)
	if s.sessions != nil {
		if err := s.sessions.CreateWebSession(ctx, store.WebSession{
			TokenHash: hash, UserID: u.ID, Source: source, SessionVersion: u.SessionVersion,
			CreatedAt: now, LastActiveAt: now, ExpiresAt: expires,
		}); err != nil {
			return nil, err
		}
	} else {
		s.mu.Lock()
		s.tokens[hash] = sessionEntry{
			source: source, lastActive: now, userID: u.ID,
			version:   u.SessionVersion,
			createdAt: now,
			expiresAt: expires,
		}
		s.mu.Unlock()
	}
	return &Session{
		Token:     token,
		UserID:    u.ID,
		User:      u,
		CreatedAt: now,
		ExpiresAt: expires,
	}, nil
}

// Logout 使指定 Token 失效。
func (s *Service) Logout(token string) error {
	if token == "" {
		return ErrInvalidToken
	}
	hash := tokenHash(token)
	if s.sessions != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := s.sessions.GetWebSession(ctx, hash); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return ErrInvalidToken
			}
			return err
		}
		return s.sessions.DeleteWebSession(ctx, hash)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tokens[hash]; !ok {
		return ErrInvalidToken
	}
	delete(s.tokens, hash)
	return nil
}

func (s *Service) revokeUser(userID string) {
	if s.sessions != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.sessions.DeleteWebSessionsByUser(ctx, userID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, entry := range s.tokens {
		if entry.userID == userID {
			delete(s.tokens, token)
		}
	}
}

// UserByToken 依据 Token 解析当前用户与其角色。
func (s *Service) UserByToken(ctx context.Context, token string) (*store.User, *store.Role, error) {
	return s.userByToken(ctx, token, true)
}

func (s *Service) RecheckToken(ctx context.Context, token string) (*store.User, *store.Role, error) {
	return s.userByToken(ctx, token, false)
}

// RecheckSessionHash revalidates a session using only its persisted token hash.
// It lets other replicas or resumed scan channels recheck the original Web
// session without receiving the bearer token.
func (s *Service) RecheckSessionHash(ctx context.Context, hash string) (*store.User, *store.Role, error) {
	if hash == "" {
		return nil, nil, ErrInvalidToken
	}
	return s.userByHash(ctx, hash, false)
}

func (s *Service) userByToken(ctx context.Context, token string, touch bool) (*store.User, *store.Role, error) {
	if token == "" {
		return nil, nil, ErrInvalidToken
	}
	return s.userByHash(ctx, tokenHash(token), touch)
}

func (s *Service) userByHash(ctx context.Context, hash string, touch bool) (*store.User, *store.Role, error) {
	var userID string
	var version int64
	now := s.now()
	if s.sessions != nil {
		session, err := s.sessions.GetWebSession(ctx, hash)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, ErrInvalidToken
		}
		if err != nil {
			return nil, nil, ErrInvalidToken
		}
		if !now.Before(session.ExpiresAt) || !now.Before(session.LastActiveAt.Add(30*time.Minute)) {
			_ = s.sessions.DeleteWebSession(ctx, hash)
			return nil, nil, ErrTokenExpired
		}
		if touch {
			if err := s.sessions.TouchWebSession(ctx, hash, now); err != nil {
				return nil, nil, ErrInvalidToken
			}
		}
		userID, version = session.UserID, session.SessionVersion
	} else {
		s.mu.Lock()
		e, ok := s.tokens[hash]
		if ok && (!now.Before(e.expiresAt) || !now.Before(e.lastActive.Add(30*time.Minute))) {
			delete(s.tokens, hash)
			s.mu.Unlock()
			return nil, nil, ErrTokenExpired
		}
		if ok && touch {
			e.lastActive = now
			s.tokens[hash] = e
		}
		s.mu.Unlock()
		if !ok {
			return nil, nil, ErrInvalidToken
		}
		if now.UTC().After(e.expiresAt) {
			s.mu.Lock()
			delete(s.tokens, hash)
			s.mu.Unlock()
			return nil, nil, ErrTokenExpired
		}
		userID, version = e.userID, e.version
	}
	u, err := s.users.Get(ctx, userID)
	if err != nil {
		return nil, nil, ErrInvalidToken
	}
	if u.Status != "active" || u.SessionVersion != version {
		if s.sessions != nil {
			_ = s.sessions.DeleteWebSession(ctx, hash)
		} else {
			s.mu.Lock()
			delete(s.tokens, hash)
			s.mu.Unlock()
		}
		return nil, nil, ErrInvalidToken
	}
	var role *store.Role
	if u.RoleID != "" {
		if r, err := s.roles.Get(ctx, u.RoleID); err == nil {
			role = r
		}
	}
	if role == nil || !allowedRoleNames[role.Name] {
		return nil, nil, ErrInvalidToken
	}
	return u, role, nil
}

// Bootstrap 初始化默认角色与 admin 用户，并对已有库执行幂等角色修复。
// admin 密码由调用方提供（环境变量/配置），不写入日志。
func (s *Service) Bootstrap(ctx context.Context, adminPassword string) error {
	return s.BootstrapWithName(ctx, DefaultAdminUsername, adminPassword)
}

// BootstrapWithName 与 Bootstrap 等价，但允许调用方指定首个管理员用户名
// （P6.12：读取 platform.auth.admin_username 配置，为空回落默认 admin）。
// 已有用户时不会重建或重命名管理员，但会修复三角色定义。
//
// 首启判定以 users 表为准（P6.1 / U-09）：库里已有用户就不再要求
// AEGISOPS_ADMIN_PASSWORD，已有库重启无需口令；只有空库首次引导才要求口令，
// 缺口令时启动失败（不允许悄悄建一个空口令管理员）。
func (s *Service) ProtectLegacyAdministrator(ctx context.Context, id string) error {
	users, ok := s.users.(interface {
		ProtectLegacyAdministrator(context.Context, string) error
	})
	if !ok {
		return errors.New("store does not support builtin administrator recovery")
	}
	return users.ProtectLegacyAdministrator(ctx, id)
}

func (s *Service) BootstrapWithName(ctx context.Context, adminUsername, adminPassword string) error {
	if strings.TrimSpace(adminUsername) == "" {
		adminUsername = DefaultAdminUsername
	}
	existing, err := s.users.List(ctx)
	if err != nil {
		return fmt.Errorf("auth: list users: %w", err)
	}
	if len(existing) > 0 {
		if err := s.reconcileRoles(ctx); err != nil {
			return err
		}
		for _, u := range existing {
			if u.Status != "active" || u.PasswordHash == "" {
				continue
			}
			r, err := s.roles.Get(ctx, u.RoleID)
			if err != nil {
				return fmt.Errorf("auth: read administrator role: %w", err)
			}
			if r.Name == RoleAdmin {
				return nil
			}
		}
		return errors.New("auth: no active local administrator; restore an administrator through controlled recovery")
	}
	if strings.TrimSpace(adminPassword) == "" {
		return errors.New("auth: first start requires an admin password (set AEGISOPS_ADMIN_PASSWORD)")
	}
	now := s.now().UTC()
	roleIDs := map[string]string{}
	for _, def := range defaultRoles() {
		id := newSecretToken()
		role := &store.Role{
			ID:          id,
			Name:        def.name,
			Description: def.description,
			Permissions: def.permissions,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := s.roles.Create(ctx, role); err != nil {
			return fmt.Errorf("auth: create role %s: %w", def.name, err)
		}
		roleIDs[def.name] = id
	}
	adminHash, err := HashPassword(adminPassword)
	if err != nil {
		return fmt.Errorf("auth: hash admin password: %w", err)
	}
	admin := &store.User{
		ID:           newSecretToken(),
		Username:     strings.TrimSpace(adminUsername),
		DisplayName:  "Administrator",
		PasswordHash: adminHash,
		RoleID:       roleIDs[RoleAdmin],
		IsBuiltin:    true,
		Status:       "active",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := s.users.Create(ctx, admin); err != nil {
		return fmt.Errorf("auth: create admin user: %w", err)
	}
	return nil
}

// reconcileRoles 保证三角色存在且权限口径与当前设计一致。方法可重复执行。
func (s *Service) reconcileRoles(ctx context.Context) error {
	roles, err := s.roles.List(ctx)
	if err != nil {
		return fmt.Errorf("auth: list roles: %w", err)
	}
	byName := make(map[string]*store.Role, len(roles))
	for _, role := range roles {
		byName[role.Name] = role
	}

	now := s.now().UTC()
	for _, def := range defaultRoles() {
		role := byName[def.name]
		if role == nil {
			role = &store.Role{
				ID:          newSecretToken(),
				Name:        def.name,
				Description: def.description,
				Permissions: append([]string(nil), def.permissions...),
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := s.roles.Create(ctx, role); err != nil {
				return fmt.Errorf("auth: create missing role %s: %w", def.name, err)
			}
			byName[def.name] = role
			continue
		}
		if !sameStrings(role.Permissions, def.permissions) {
			role.Permissions = append([]string(nil), def.permissions...)
			role.Description = def.description
			role.UpdatedAt = now
			if err := s.roles.Update(ctx, role); err != nil {
				return fmt.Errorf("auth: normalize role %s: %w", def.name, err)
			}
		}
	}

	return nil
}

type roleDef struct {
	name        string
	description string
	permissions []string
}

func defaultRoles() []roleDef {
	return []roleDef{
		{name: RoleAdmin, description: "管理员：全部平台权限", permissions: []string{"*"}},
		{name: RoleUser, description: "普通用户：在授权范围内诊断及体检", permissions: []string{permission.ScanExecute, permission.SkillRead, permission.TaskRead, permission.TaskWrite, permission.ScriptRead}},
	}
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// HashPassword 用 argon2id 生成带参数与盐的密码哈希（P1.5 验收）。
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("auth: password must not be empty")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads,
		enc.EncodeToString(salt), enc.EncodeToString(key),
	), nil
}

func verifyPassword(encoded, password string) (bool, error) {
	if password == "" {
		return false, nil
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("auth: unsupported password hash format")
	}
	vParts := strings.Split(parts[2], "=")
	if len(vParts) != 2 || vParts[1] != strconv.Itoa(argon2.Version) {
		return false, errors.New("auth: unsupported argon2 version")
	}
	memory, iterations, threads, err := parseArgonParams(parts[3])
	if err != nil {
		return false, err
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("auth: decode salt: %w", err)
	}
	want, err := enc.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("auth: decode hash: %w", err)
	}
	got := argon2.IDKey([]byte(password), salt, iterations, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func parseArgonParams(raw string) (memory uint32, iterations uint32, threads uint8, err error) {
	for _, part := range strings.Split(raw, ",") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			return 0, 0, 0, errors.New("auth: invalid argon2 params format")
		}
		n, perr := strconv.ParseUint(kv[1], 10, 32)
		if perr != nil {
			return 0, 0, 0, fmt.Errorf("auth: invalid argon2 param %s: %w", kv[0], perr)
		}
		switch kv[0] {
		case "m":
			memory = uint32(n)
		case "t":
			iterations = uint32(n)
		case "p":
			threads = uint8(n)
		default:
			return 0, 0, 0, fmt.Errorf("auth: unknown argon2 param %s", kv[0])
		}
	}
	if memory == 0 || iterations == 0 || threads == 0 {
		return 0, 0, 0, errors.New("auth: argon2 params must be positive")
	}
	return memory, iterations, threads, nil
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// TokenHash returns the persisted session index key for a bearer token.
func TokenHash(token string) string { return tokenHash(token) }
func newSecretToken() string { return rand.Text() }
