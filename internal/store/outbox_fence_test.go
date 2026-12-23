package store

import (
	"context"
	"testing"
	"time"
)

func TestOutboxFence(t *testing.T) { runOutboxFence(t, newTestStore(t).(*dbStore)) }
func TestOutboxFenceMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runOutboxFence(t, s.(*dbStore))
}
func runOutboxFence(t *testing.T, db *dbStore) {
	ctx := context.Background()
	mustV20(t, db.EnqueueOutboxEvent(ctx, v21OutboxEvent("fenced")))
	first, err := db.ClaimOutboxEvent(ctx, "same-worker", time.Minute)
	mustV20(t, err)
	execV19TestSQL(t, db, "UPDATE platform_outbox SET lease_until=? WHERE event_id='fenced'", executionNow().Add(-time.Second))
	requireV19Error(t, db.FinishOutboxClaim(ctx, first.Fence(), true), ErrOutboxConflict)
	next, err := db.ClaimOutboxEvent(ctx, "same-worker", time.Minute)
	mustV20(t, err)
	if next.ClaimGeneration != first.ClaimGeneration+1 {
		t.Fatal("claim generation did not advance")
	}
	requireV19Error(t, db.FinishOutboxClaim(ctx, first.Fence(), true), ErrOutboxConflict)
	requireV19Error(t, db.FinishOutboxClaim(ctx, first.Fence(), false), ErrOutboxConflict)
	wrong := next.Fence()
	wrong.WorkerID = "other"
	requireV19Error(t, db.FinishOutboxClaim(ctx, wrong, true), ErrOutboxConflict)
	mustV20(t, db.FinishOutboxClaim(ctx, next.Fence(), false))
	requireV19Error(t, db.FinishOutboxClaim(ctx, next.Fence(), false), ErrOutboxConflict)
	execV19TestSQL(t, db, "UPDATE platform_outbox SET next_attempt_at=? WHERE event_id='fenced'", executionNow())
	last, err := db.ClaimOutboxEvent(ctx, "new-worker", time.Minute)
	mustV20(t, err)
	mustV20(t, db.FinishOutboxClaim(ctx, last.Fence(), true))
	mustV20(t, db.FinishOutboxClaim(ctx, last.Fence(), true))
	requireV19Error(t, db.FinishOutboxClaim(ctx, next.Fence(), true), ErrOutboxConflict)
	// A competing delivery confirmation must not erase another Gateway's
	// independent obligation to apply a revocation.
	event := v21OutboxEvent("broadcast")
	event.Type = "access_lease.revoked"
	mustV20(t, db.EnqueueOutboxEvent(ctx, event))
	broadcast, err := db.ClaimOutboxEvent(ctx, "dispatcher", time.Minute)
	mustV20(t, err)
	mustV20(t, db.FinishOutboxClaim(ctx, broadcast.Fence(), true))
	mustV20(t, db.AckOutboxGroup(ctx, event.EventID, "gateway-a"))
	a, err := db.ListGatewayRevocations(ctx, "gateway-a", 10)
	mustV20(t, err)
	b, err := db.ListGatewayRevocations(ctx, "gateway-b", 10)
	mustV20(t, err)
	if len(a) != 0 || len(b) != 1 || b[0].EventID != event.EventID {
		t.Fatalf("independent broadcast lost: %+v %+v", a, b)
	}
}
