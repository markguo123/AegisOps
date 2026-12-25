package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// WebSession is the persisted index entry for an issued Web session token. Only
// the token hash is stored; the plaintext token never reaches storage.
type WebSession struct {
	TokenHash, UserID, Source string
	SessionVersion            int64
	CreatedAt, LastActiveAt   time.Time
	ExpiresAt                 time.Time
}

type WebSessionStore interface {
	CreateWebSession(context.Context, WebSession) error
	GetWebSession(context.Context, string) (*WebSession, error)
	TouchWebSession(context.Context, string, time.Time) error
	DeleteWebSession(context.Context, string) error
	DeleteWebSessionsByUser(context.Context, string) error
	DeleteWebSessionsBySource(context.Context, string) error
}

func (st *userStore) WebSessions() WebSessionStore { return st.s }

func (s *dbStore) CreateWebSession(ctx context.Context, session WebSession) error {
	if session.TokenHash == "" || session.UserID == "" || !session.ExpiresAt.After(session.CreatedAt) {
		return errors.New("invalid web session")
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO web_sessions (token_hash,user_id,source,session_version,created_at,last_active_at,expires_at) VALUES (?,?,?,?,?,?,?)",
		session.TokenHash, session.UserID, session.Source, session.SessionVersion, session.CreatedAt.UTC(), session.LastActiveAt.UTC(), session.ExpiresAt.UTC())
	return mapErr(err, "create web session")
}

func (s *dbStore) GetWebSession(ctx context.Context, tokenHash string) (*WebSession, error) {
	if tokenHash == "" {
		return nil, ErrNotFound
	}
	var session WebSession
	err := s.db.QueryRowContext(ctx, "SELECT token_hash,user_id,source,session_version,created_at,last_active_at,expires_at FROM web_sessions WHERE token_hash=?", tokenHash).
		Scan(&session.TokenHash, &session.UserID, &session.Source, &session.SessionVersion, &session.CreatedAt, &session.LastActiveAt, &session.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, mapErr(err, "get web session")
	}
	return &session, nil
}

func (s *dbStore) TouchWebSession(ctx context.Context, tokenHash string, now time.Time) error {
	result, err := s.db.ExecContext(ctx, "UPDATE web_sessions SET last_active_at=? WHERE token_hash=?", now.UTC(), tokenHash)
	if err != nil {
		return mapErr(err, "touch web session")
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *dbStore) DeleteWebSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE token_hash=?", tokenHash)
	return mapErr(err, "delete web session")
}

func (s *dbStore) DeleteWebSessionsByUser(ctx context.Context, userID string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE user_id=?", userID)
	return mapErr(err, "delete user web sessions")
}

func (s *dbStore) DeleteWebSessionsBySource(ctx context.Context, source string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE source=?", source)
	return mapErr(err, "delete source web sessions")
}
