package store

import "context"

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
