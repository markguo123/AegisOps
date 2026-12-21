package store

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

const (
	// IdempotencyOperationCreateSession maps one draft key to its session id.
	IdempotencyOperationCreateSession = "session.create"
	// IdempotencyOperationSendMessage maps one request key to its turn id.
	IdempotencyOperationSendMessage = "session.send"
	// DefaultIdempotencyTTL is the retention window for duplicates and pending drafts.
	DefaultIdempotencyTTL = 24 * time.Hour
)

var (
	// ErrIdempotencyConflict means the same key was reused with different content.
	ErrIdempotencyConflict = errors.New("store: idempotency key reused with different content")
	// ErrIdempotencyExpired means the key expired or was invalidated by deletion.
	ErrIdempotencyExpired = errors.New("store: idempotency key expired or invalidated")
)

// ChatIdempotency is an optional reservation written in the same transaction as
// the session/turn it refers to. Material is canonical request content and is
// only used to compute a keyed fingerprint; it is never persisted.
type ChatIdempotency struct {
	UserID    string
	Operation string
	Key       string
	Material  string
	TTL       time.Duration
}

// ChatIdempotencyResult describes either a duplicate hit or an invalidation.
type ChatIdempotencyResult struct {
	SessionID   string
	TurnID      string
	TurnStatus  session.TurnStatus
	Duplicate   bool
	Invalidated bool
	Conflict    bool
}

// ChatIdempotencyStore is the read/lookup capability for first-send idempotency.
type ChatIdempotencyStore interface {
	LookupChatIdempotency(ctx context.Context, userID, operation, key, material string) (ChatIdempotencyResult, error)
}

var _ ChatIdempotencyStore = (*dbStore)(nil)

// LookupChatIdempotency checks a key before any cluster binding or model
// preflight. Expired/deleted keys are marked invalidated in the same call.
func (s *dbStore) LookupChatIdempotency(ctx context.Context, userID, operation, key, material string) (ChatIdempotencyResult, error) {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(operation) == "" || strings.TrimSpace(key) == "" {
		return ChatIdempotencyResult{}, nil
	}
	hmacKey, err := s.sessionIdempotencySecret(ctx)
	if err != nil {
		return ChatIdempotencyResult{}, err
	}
	var result ChatIdempotencyResult
	err = s.withChatTx(ctx, func(tx *sql.Tx) error {
		found, res, err := s.checkChatIdempotencyTx(ctx, tx, userID, operation, key, material, hmacKey, time.Now().UTC())
		if err != nil {
			return err
		}
		if found {
			result = res
		}
		return nil
	})
	if err != nil {
		return ChatIdempotencyResult{}, err
	}
	if result.Conflict {
		return result, ErrIdempotencyConflict
	}
	if result.Invalidated {
		return result, ErrIdempotencyExpired
	}
	return result, nil
}

// sessionIdempotencySecret loads or lazily creates the persistent HMAC key used
// for idempotency fingerprints. It is called outside chat transactions so the
// single-connection SQLite pool cannot self-deadlock.
func (s *dbStore) sessionIdempotencySecret(ctx context.Context) ([]byte, error) {
	s.idemMu.Lock()
	defer s.idemMu.Unlock()
	if len(s.idemKey) > 0 {
		return s.idemKey, nil
	}
	const selectSQL = `SELECT secret FROM session_idempotency_secret WHERE id = 'default'`
	var encoded string
	err := s.db.QueryRowContext(ctx, selectSQL).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		raw := make([]byte, 32)
		if _, randErr := rand.Read(raw); randErr != nil {
			return nil, fmt.Errorf("generate idempotency secret: %w", randErr)
		}
		encoded = base64.RawStdEncoding.EncodeToString(raw)
		_, insertErr := s.db.ExecContext(ctx,
			`INSERT INTO session_idempotency_secret (id, secret, created_at) VALUES ('default', ?, ?)`,
			encoded, time.Now().UTC())
		if insertErr != nil {
			if !isUniqueViolation(insertErr) {
				return nil, fmt.Errorf("create idempotency secret: %w", insertErr)
			}
			if err := s.db.QueryRowContext(ctx, selectSQL).Scan(&encoded); err != nil {
				return nil, fmt.Errorf("load idempotency secret: %w", err)
			}
		}
	} else if err != nil {
		return nil, fmt.Errorf("load idempotency secret: %w", err)
	}
	key, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(key) == 0 {
		return nil, fmt.Errorf("decode idempotency secret")
	}
	s.idemKey = key
	return key, nil
}

func idempotencyFingerprint(key []byte, userID, operation, material string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, userID)
	_, _ = mac.Write([]byte{0})
	_, _ = io.WriteString(mac, operation)
	_, _ = mac.Write([]byte{0})
	_, _ = io.WriteString(mac, material)
	return hex.EncodeToString(mac.Sum(nil))
}

// checkChatIdempotencyTx performs the lookup inside an existing transaction.
// When mutate is enabled through the passed tx (always true here), expired or
// dangling mappings are marked invalidated and pending drafts are removed.
func (s *dbStore) checkChatIdempotencyTx(ctx context.Context, tx *sql.Tx, userID, operation, key, material string, hmacKey []byte, now time.Time) (bool, ChatIdempotencyResult, error) {
	query := `SELECT fingerprint, session_id, turn_id, expires_at, invalidated_at
		FROM session_idempotency_keys WHERE user_id = ? AND operation = ? AND idem_key = ?`
	if s.dialect != nil && s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var (
		fingerprint string
		sessionID   string
		turnID      string
		expiresAt   time.Time
		invalidated sql.NullTime
	)
	err := tx.QueryRowContext(ctx, query, userID, operation, key).
		Scan(&fingerprint, &sessionID, &turnID, &expiresAt, &invalidated)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ChatIdempotencyResult{}, nil
	}
	if err != nil {
		return false, ChatIdempotencyResult{}, fmt.Errorf("lookup idempotency key: %w", err)
	}
	result := ChatIdempotencyResult{}
	if invalidated.Valid || !now.Before(expiresAt) {
		if !invalidated.Valid {
			if _, err := tx.ExecContext(ctx, `
				UPDATE session_idempotency_keys SET invalidated_at = ?
				WHERE user_id = ? AND operation = ? AND idem_key = ? AND invalidated_at IS NULL`,
				now, userID, operation, key); err != nil {
				return false, result, fmt.Errorf("invalidate expired idempotency key: %w", err)
			}
		}
		result.Invalidated = true
		if operation == IdempotencyOperationCreateSession {
			if err := cleanupExpiredDraftTx(ctx, tx, sessionID, now); err != nil {
				return false, result, err
			}
		}
		return true, result, nil
	}
	expected := idempotencyFingerprint(hmacKey, userID, operation, material)
	if !hmac.Equal([]byte(expected), []byte(fingerprint)) {
		result.Conflict = true
		return true, result, nil
	}
	switch operation {
	case IdempotencyOperationCreateSession:
		ok, err := sessionOwnedTx(ctx, tx, sessionID, userID)
		if err != nil {
			return false, result, err
		}
		if !ok {
			if err := invalidateKeyTx(ctx, tx, userID, operation, key, now); err != nil {
				return false, result, err
			}
			result.Invalidated = true
			return true, result, nil
		}
		result.SessionID = sessionID
		result.Duplicate = true
	case IdempotencyOperationSendMessage:
		var (
			status      string
			turnSession string
			turnUser    string
			sessionUser string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT t.status, t.session_id, t.user_id, s.user_id
			FROM turns t JOIN sessions s ON s.id = t.session_id
			WHERE t.id = ?`, turnID).Scan(&status, &turnSession, &turnUser, &sessionUser)
		if errors.Is(err, sql.ErrNoRows) || (err == nil &&
			(turnSession != sessionID || turnUser != userID || sessionUser != userID || turnID == "")) {
			if err := invalidateKeyTx(ctx, tx, userID, operation, key, now); err != nil {
				return false, result, err
			}
			result.Invalidated = true
			return true, result, nil
		}
		if err != nil {
			return false, result, fmt.Errorf("lookup idempotent turn: %w", err)
		}
		result.SessionID = sessionID
		result.TurnID = turnID
		result.TurnStatus = session.TurnStatus(status)
		result.Duplicate = true
	default:
		result.Conflict = true
	}
	return true, result, nil
}

func sessionOwnedTx(ctx context.Context, tx *sql.Tx, sessionID, userID string) (bool, error) {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT user_id FROM sessions WHERE id = ?`, sessionID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup idempotent session: %w", err)
	}
	return owner == userID, nil
}

func invalidateKeyTx(ctx context.Context, tx *sql.Tx, userID, operation, key string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE session_idempotency_keys SET invalidated_at = ?
		WHERE user_id = ? AND operation = ? AND idem_key = ? AND invalidated_at IS NULL`,
		now, userID, operation, key)
	if err != nil {
		return fmt.Errorf("invalidate idempotency key: %w", err)
	}
	return nil
}

// cleanupExpiredDraftTx removes a still-pending draft session after its create
// key expires. Non-draft or already-visible sessions are left untouched.
func cleanupExpiredDraftTx(ctx context.Context, tx *sql.Tx, sessionID string, now time.Time) error {
	var pending int
	err := tx.QueryRowContext(ctx, `SELECT pending_first_turn FROM sessions WHERE id = ?`, sessionID).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup pending draft: %w", err)
	}
	if pending == 0 {
		return nil
	}
	_, err = deleteSessionRowsTx(ctx, tx, sessionID, now)
	return err
}

func insertChatIdempotencyTx(ctx context.Context, tx *sql.Tx, idem *ChatIdempotency, sessionID, turnID, fingerprint string, now time.Time) error {
	ttl := idem.TTL
	if ttl <= 0 {
		ttl = DefaultIdempotencyTTL
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO session_idempotency_keys
			(user_id, operation, idem_key, fingerprint, session_id, turn_id, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		idem.UserID, idem.Operation, idem.Key, fingerprint, sessionID, turnID, now, now.Add(ttl))
	if err != nil {
		return fmt.Errorf("insert idempotency key: %w", mapErr(err, "insert idempotency key"))
	}
	return nil
}

// deleteSessionRowsTx removes all session-owned rows and invalidates its
// idempotency mappings. It returns whether the sessions row existed.
func deleteSessionRowsTx(ctx context.Context, tx *sql.Tx, id string, now time.Time) (bool, error) {
	for _, query := range []string{
		`DELETE FROM steps WHERE session_id = ?`,
		`DELETE FROM turns WHERE session_id = ?`,
		`DELETE FROM chat_chunks WHERE session_id = ?`,
		`DELETE FROM chat_items WHERE session_id = ?`,
		`DELETE FROM chat_events WHERE session_id = ?`,
		`DELETE FROM chat_stream_heads WHERE session_id = ?`,
		`DELETE FROM chat_commits WHERE session_id = ?`,
		`DELETE FROM chat_legacy_migrations WHERE session_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return false, fmt.Errorf("delete session rows: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("delete session: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete session rows affected: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE session_idempotency_keys SET invalidated_at = ?
		WHERE session_id = ? AND invalidated_at IS NULL`, now, id); err != nil {
		return false, fmt.Errorf("invalidate session idempotency keys: %w", err)
	}
	return affected > 0, nil
}
