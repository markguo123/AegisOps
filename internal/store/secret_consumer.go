package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/model"
)

var ErrSecretConsumerNotReady = errors.New("secret consumer not ready")

type SecretConsumerStore interface {
	RegisterSecretConsumer(context.Context, RunFence, model.SecretConsumer) error
	GetSecretConsumer(context.Context, string) (*model.SecretConsumer, error)
	ConsumeSecretConsumer(context.Context, RunFence, string, string) error
}

func secretConsumerID(execution string) string {
	return ExecutionFieldDigest("secret-consumer\x00" + execution)
}

func (s *dbStore) RegisterSecretConsumer(ctx context.Context, fence RunFence, consumer model.SecretConsumer) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, _, _, _, err := s.lockRun(ctx, tx, fence); err != nil {
			return err
		}
		if consumer.RunID != fence.RunID || consumer.Holder != fence.WorkerID || consumer.Generation != fence.Generation || consumer.PublicKey == "" || !consumer.ExpiresAt.After(executionNow()) || consumer.ExpiresAt.After(executionNow().Add(2*time.Minute)) {
			return ErrRunClaimConflict
		}
		var run string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(run_id,'') FROM executions WHERE execution_id=?", consumer.ExecutionID).Scan(&run); err != nil || run != fence.RunID {
			return ErrExecutionClaimConflict
		}
		var saved string
		var used sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT data,used_by FROM gateway_requests WHERE observation_id=?", secretConsumerID(consumer.ExecutionID)).Scan(&saved, &used)
		if err == nil {
			var old model.SecretConsumer
			if used.Valid || json.Unmarshal([]byte(saved), &old) != nil || old.PublicKey != consumer.PublicKey || old.Holder != consumer.Holder || old.Generation != consumer.Generation || !old.ExpiresAt.After(executionNow()) {
				return ErrExecutionResultConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		raw, _ := json.Marshal(consumer)
		_, err = tx.ExecContext(ctx, "INSERT INTO gateway_requests(observation_id,execution_id,gateway_id,data,created_at) VALUES(?,?,?,?,?)", secretConsumerID(consumer.ExecutionID), consumer.ExecutionID, consumer.Holder, string(raw), executionNow())
		return err
	})
}

func (s *dbStore) GetSecretConsumer(ctx context.Context, execution string) (*model.SecretConsumer, error) {
	var raw string
	var used sql.NullString
	if err := s.db.QueryRowContext(ctx, "SELECT data,used_by FROM gateway_requests WHERE observation_id=?", secretConsumerID(execution)).Scan(&raw, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSecretConsumerNotReady
		}
		return nil, err
	}
	var consumer model.SecretConsumer
	if json.Unmarshal([]byte(raw), &consumer) != nil || used.Valid || consumer.ExecutionID != execution || !consumer.ExpiresAt.After(executionNow()) {
		return nil, ErrExecutionResultConflict
	}
	run, err := s.GetRunSnapshot(ctx, consumer.RunID)
	if err != nil || run.Fence.WorkerID != consumer.Holder || run.Fence.Generation != consumer.Generation || !run.LeaseUntil.After(executionNow()) || run.Status != "claimed" && run.Status != "running" {
		return nil, ErrRunClaimConflict
	}
	return &consumer, nil
}

func (s *dbStore) ConsumeSecretConsumer(ctx context.Context, fence RunFence, execution, public string) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, _, _, _, err := s.lockRun(ctx, tx, fence); err != nil {
			return err
		}
		var raw string
		if err := tx.QueryRowContext(ctx, "SELECT data FROM gateway_requests WHERE observation_id=?", secretConsumerID(execution)).Scan(&raw); err != nil {
			return err
		}
		var consumer model.SecretConsumer
		if json.Unmarshal([]byte(raw), &consumer) != nil || consumer.RunID != fence.RunID || consumer.Holder != fence.WorkerID || consumer.Generation != fence.Generation || consumer.PublicKey != public || !consumer.ExpiresAt.After(executionNow()) {
			return ErrExecutionResultConflict
		}
		return executionAffected(ErrExecutionResultConflict, tx.ExecContext, ctx, "UPDATE gateway_requests SET used_by=? WHERE observation_id=? AND used_by IS NULL", fence.WorkerID, secretConsumerID(execution))
	})
}
