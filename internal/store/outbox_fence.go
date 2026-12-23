package store

import (
	"context"
	"database/sql"
	"time"
)

func migrateOutboxFence(ctx context.Context, tx *sql.Tx, d dialect) error {
	_, err := tx.ExecContext(ctx, d.addColumn("platform_outbox", column{name: "claim_generation", kind: colInt, def: "0"}))
	if err != nil && !d.isDuplicateColumnErr(err) {
		return err
	}
	return nil
}

type OutboxFence struct {
	EventID, WorkerID string
	Generation        int64
}

// FencedPlatformOutboxStore is the dispatcher-facing API. Event-ID-only legacy
// completion methods are intentionally excluded from the service boundary.
type FencedPlatformOutboxStore interface {
	ClaimOutboxEvent(context.Context, string, time.Duration) (*OutboxEvent, error)
	FinishOutboxClaim(context.Context, OutboxFence, bool) error
	ListGatewayRevocations(context.Context, string, int) ([]OutboxEvent, error)
	AckOutboxGroup(context.Context, string, string) error
}

var _ FencedPlatformOutboxStore = (*dbStore)(nil)

func (e OutboxEvent) Fence() OutboxFence {
	return OutboxFence{e.EventID, e.ClaimedBy.String, e.ClaimGeneration}
}

// FinishOutboxClaim fences acknowledgements and retries against the exact claim.
// Successful confirmation can be replayed by that generation after its lease
// ends. Failed deliveries require a live lease and release ownership for retry.
func (s *dbStore) FinishOutboxClaim(ctx context.Context, fence OutboxFence, delivered bool) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		event, err := s.lockOutboxEvent(ctx, tx, fence.EventID)
		if err != nil {
			return err
		}
		if fence.Generation <= 0 || event.ClaimGeneration != fence.Generation || !event.ClaimedBy.Valid || event.ClaimedBy.String != fence.WorkerID {
			return ErrOutboxConflict
		}
		if event.DeliveredAt.Valid {
			if delivered {
				return nil
			}
			return ErrOutboxConflict
		}
		now := executionNow()
		if !event.LeaseUntil.Valid || !event.LeaseUntil.Time.After(now) {
			return ErrOutboxConflict
		}
		if delivered {
			_, err = tx.ExecContext(ctx, "UPDATE platform_outbox SET delivered_at=?,lease_until=NULL WHERE event_id=?", now, event.EventID)
		} else {
			delay := min(time.Second<<min(event.Attempts, 9), 5*time.Minute)
			_, err = tx.ExecContext(ctx, "UPDATE platform_outbox SET attempts=attempts+1,next_attempt_at=?,lease_until=NULL,claimed_by=NULL WHERE event_id=?", now.Add(delay), event.EventID)
		}
		return err
	})
}
