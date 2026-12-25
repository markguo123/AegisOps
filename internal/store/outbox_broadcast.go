package store

import (
	"context"
	"database/sql"
	"errors"
)

// ListGatewayRevocations preserves independent delivery to every Gateway even
// after the ordinary outbox dispatcher has confirmed its own notification.
// Startup with an empty cache may process retained revocations safely. Acks
// must follow actual cache invalidation and termination of matching streams.
func (s *dbStore) ListGatewayRevocations(ctx context.Context, group string, limit int) ([]OutboxEvent, error) {
	if group == "" || limit < 1 || limit > 500 {
		return nil, ErrOutboxConflict
	}
	return listV21(ctx, s.db, scanOutboxEvent, outboxSelect+" WHERE `type`='access_lease.revoked' AND NOT EXISTS (SELECT 1 FROM platform_outbox_acks a WHERE a.event_id=platform_outbox.event_id AND a.consumer_group=?) ORDER BY created_at,event_id LIMIT ?", group, limit)
}

// OutboxGroupAcksExist reports whether a consumer group has ever acknowledged a
// revocation. A Gateway replica that never acknowledged anything has an empty
// local cache by definition (see 02 §多副本撤权一致): its consumption watermark
// starts at the current position instead of replaying retained history, because
// its first request still goes through the synchronous /authorize check.
func (s *dbStore) OutboxGroupAcksExist(ctx context.Context, group string) (bool, error) {
	if group == "" {
		return false, ErrOutboxConflict
	}
	var found int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM platform_outbox_acks WHERE consumer_group=? LIMIT 1", group).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, mapErr(err, "read outbox consumer group")
	}
	return true, nil
}
