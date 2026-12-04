package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var ErrIdempotencyConflict = errors.New("store: idempotency fingerprint conflict")

type IdempotencyRecord struct {
	Principal, Method, Path, IdemKey, Fingerprint string
	Response                                      sql.NullString
	StatusCode                                    sql.NullInt64
	CreatedAt, ExpiresAt                          time.Time
	// Inserted is true only for the Begin call that created the record.
	Inserted bool
}

type APIIdempotencyStore interface {
	BeginIdempotent(context.Context, string, string, string, string, string) (*IdempotencyRecord, error)
	CompleteIdempotent(context.Context, string, string, string, string, string, int, string) error
	GetIdempotent(context.Context, string, string, string, string) (*IdempotencyRecord, error)
	PurgeIdempotencyExpired(context.Context, time.Time, int) (int64, error)
}

var _ APIIdempotencyStore = (*dbStore)(nil)

const idemKeyWhere = "principal=? AND `method`=? AND `path`=? AND idem_key=?"

func (s *dbStore) BeginIdempotent(ctx context.Context, principal, method, path, idemKey, fingerprint string) (*IdempotencyRecord, error) {
	now := executionNow()
	record := IdempotencyRecord{
		Principal: principal, Method: method, Path: path, IdemKey: idemKey, Fingerprint: fingerprint,
		CreatedAt: now, ExpiresAt: now.AddDate(0, 0, 90), Inserted: true,
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO api_idempotency (principal,`method`,`path`,idem_key,fingerprint,created_at,expires_at) VALUES (?,?,?,?,?,?,?)",
		principal, method, path, idemKey, fingerprint, record.CreatedAt, record.ExpiresAt)
	if isUniqueViolation(err) {
		existing, err := s.GetIdempotent(ctx, principal, method, path, idemKey)
		if err != nil {
			return nil, err
		}
		if existing.Fingerprint != fingerprint {
			return nil, ErrIdempotencyConflict
		}
		return existing, nil
	}
	if err != nil {
		return nil, mapErr(err, "begin idempotent request")
	}
	return &record, nil
}

func (s *dbStore) CompleteIdempotent(ctx context.Context, principal, method, path, idemKey, fingerprint string, statusCode int, response string) error {
	if !json.Valid([]byte(response)) {
		return fmt.Errorf("invalid idempotent response JSON")
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT fingerprint FROM api_idempotency WHERE " + idemKeyWhere
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var existing string
		if err := tx.QueryRowContext(ctx, query, principal, method, path, idemKey).Scan(&existing); err != nil {
			return mapErr(err, "lock idempotent request")
		}
		if existing != fingerprint {
			return ErrIdempotencyConflict
		}
		_, err := tx.ExecContext(ctx, "UPDATE api_idempotency SET response=?, status_code=? WHERE "+idemKeyWhere,
			response, statusCode, principal, method, path, idemKey)
		return mapErr(err, "complete idempotent request")
	})
}

func (s *dbStore) GetIdempotent(ctx context.Context, principal, method, path, idemKey string) (*IdempotencyRecord, error) {
	var r IdempotencyRecord
	err := s.db.QueryRowContext(ctx, "SELECT principal,`method`,`path`,idem_key,fingerprint,response,status_code,created_at,expires_at FROM api_idempotency WHERE "+idemKeyWhere,
		principal, method, path, idemKey).Scan(&r.Principal, &r.Method, &r.Path, &r.IdemKey, &r.Fingerprint, &r.Response, &r.StatusCode, &r.CreatedAt, &r.ExpiresAt)
	if err != nil {
		return nil, mapErr(err, "get idempotent request")
	}
	return &r, nil
}
