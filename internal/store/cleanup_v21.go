package store

import (
	"context"
	"database/sql"
	"time"
)

func (s *dbStore) PurgeTaskEvents(ctx context.Context, olderThan time.Time, batch int) (int64, error) {
	return s.purgeV21(ctx, batch, olderThan,
		"SELECT task_id,seq FROM task_events WHERE created_at<? ORDER BY created_at,task_id,seq",
		"DELETE FROM task_events WHERE task_id=? AND seq=? AND created_at<?",
		func(row scanner) ([]any, error) {
			var taskID string
			var seq int64
			err := row.Scan(&taskID, &seq)
			return []any{taskID, seq}, err
		}, false)
}

func (s *dbStore) PurgeOutboxDelivered(ctx context.Context, olderThan time.Time, batch int) (int64, error) {
	return s.purgeV21(ctx, batch, olderThan,
		"SELECT event_id FROM platform_outbox WHERE delivered_at<? ORDER BY delivered_at,event_id",
		"DELETE FROM platform_outbox WHERE event_id=? AND delivered_at<?",
		func(row scanner) ([]any, error) {
			id, err := scanV21String(row)
			return []any{id}, err
		}, true)
}

func (s *dbStore) PurgeIdempotencyExpired(ctx context.Context, now time.Time, batch int) (int64, error) {
	return s.purgeV21(ctx, batch, now,
		"SELECT principal,`method`,`path`,idem_key FROM api_idempotency WHERE expires_at<=? ORDER BY expires_at,principal,`method`,`path`,idem_key",
		"DELETE FROM api_idempotency WHERE "+idemKeyWhere+" AND expires_at<=?",
		func(row scanner) ([]any, error) {
			var principal, method, path, key string
			err := row.Scan(&principal, &method, &path, &key)
			return []any{principal, method, path, key}, err
		}, false)
}

func (s *dbStore) purgeV21(ctx context.Context, batch int, cutoff time.Time, selectKeys, deleteKey string, scan func(scanner) ([]any, error), deleteAcks bool) (int64, error) {
	if batch <= 0 {
		return 0, nil
	}
	var count int64
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		keys, err := listV21(ctx, tx, scan, selectKeys+" LIMIT ?", cutoff, min(batch, 500))
		if err != nil {
			return err
		}
		for _, key := range keys {
			result, err := tx.ExecContext(ctx, deleteKey, append(key, cutoff)...)
			if err != nil {
				return err
			}
			deleted, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if deleteAcks && deleted != 0 {
				if _, err := tx.ExecContext(ctx, "DELETE FROM platform_outbox_acks WHERE event_id=?", key[0]); err != nil {
					return err
				}
			}
			count += deleted
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
