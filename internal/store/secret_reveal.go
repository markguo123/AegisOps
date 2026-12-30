package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"time"
)

type SecretRevealStore interface {
	CreateSecretReveal(context.Context, model.SecretRevealTicket) error
	ReadSecretReveal(context.Context, string) (*model.SecretRevealTicket, error)
	AdmitSecretReveal(context.Context, string, string, bool) error
}

func (s *dbStore) CreateSecretReveal(ctx context.Context, t model.SecretRevealTicket) error {
	if t.ID == "" || t.SessionHash == "" || !t.ExpiresAt.After(executionNow()) || t.ExpiresAt.After(executionNow().Add(30*time.Second)) {
		return ErrExecutionResultConflict
	}
	raw, e := json.Marshal(t)
	if e != nil {
		return e
	}
	_, e = s.db.ExecContext(ctx, "INSERT INTO gateway_requests(observation_id,execution_id,gateway_id,data,created_at) VALUES(?,?,?,?,?)", t.ID, t.ID, "api-secret-reveal", string(raw), executionNow())
	return e
}
func (s *dbStore) ReadSecretReveal(ctx context.Context, id string) (*model.SecretRevealTicket, error) {
	var raw string
	if e := s.db.QueryRowContext(ctx, "SELECT data FROM gateway_requests WHERE observation_id=? AND gateway_id='api-secret-reveal'", id).Scan(&raw); e != nil {
		return nil, e
	}
	var t model.SecretRevealTicket
	if json.Unmarshal([]byte(raw), &t) != nil || t.ID != id || !t.ExpiresAt.After(executionNow()) {
		return nil, ErrExecutionResultConflict
	}
	return &t, nil
}
func (s *dbStore) AdmitSecretReveal(ctx context.Context, id, gateway string, recheck bool) error {
	if gateway == "" {
		return ErrGatewayDispatchConflict
	}
	if !recheck {
		return executionAffected(ErrGatewayDispatchConflict, s.db.ExecContext, ctx, "UPDATE gateway_requests SET used_by=? WHERE observation_id=? AND gateway_id='api-secret-reveal' AND used_by IS NULL", gateway, id)
	}
	var owner sql.NullString
	if e := s.db.QueryRowContext(ctx, "SELECT used_by FROM gateway_requests WHERE observation_id=?", id).Scan(&owner); e != nil {
		return e
	}
	if !owner.Valid || owner.String != gateway {
		return ErrGatewayDispatchConflict
	}
	return nil
}
