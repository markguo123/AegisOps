package notifications

import (
	"context"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

// RevocationStore is the broadcast reading surface. Unlike the competing
// dispatcher it never claims events and never marks them delivered: revocation
// is a broadcast to every Gateway replica, so each replica keeps its own
// acknowledgement (platform_outbox_acks) and the event stays pending for the
// replicas that have not answered yet.
type RevocationStore interface {
	ListGatewayRevocations(context.Context, string, int) ([]store.OutboxEvent, error)
	AckOutboxGroup(context.Context, string, string) error
	OutboxGroupAcksExist(context.Context, string) (bool, error)
}

// Broadcaster pushes every unacknowledged access_lease.revoked event to every
// configured Gateway replica and acknowledges per replica, after the replica
// reports that it actually closed the matching streams.
//
// The acknowledgement is deliberately not folded into the ordinary outbox
// delivery state: one replica's ack must not hide the event from the others
// (07 §撤权通知). A lost response, a restart or a failed handshake therefore
// leaves that replica's group unacked and the event is replayed on the next
// pass, while already-acked replicas are skipped by the query itself.
type Broadcaster struct {
	Store    RevocationStore
	Peers    []Peer
	Delivery Delivery
	// Batch bounds how many revisions one replica receives per pass. Ordering is
	// created_at,event_id: a replica's revocations are replayed in the order they
	// happened, so a failed delivery stops that replica's pass instead of letting
	// later events overtake it.
	Batch int
}

// Once performs one pass over all replicas and reports whether it found work.
func (b *Broadcaster) Once(ctx context.Context) (bool, error) {
	if b.Store == nil || b.Delivery == nil || len(b.Peers) == 0 {
		return false, errors.New("revocation broadcaster unavailable")
	}
	limit := b.Batch
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return false, errors.New("invalid revocation batch")
	}
	work := false
	var failures []error
	for _, peer := range b.Peers {
		group, err := Group(peer)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		events, err := b.Store.ListGatewayRevocations(ctx, group, limit)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if len(events) == 0 {
			continue
		}
		work = true
		if err := b.deliver(ctx, peer, group, events); err != nil {
			failures = append(failures, err)
		}
	}
	return work, errors.Join(failures...)
}

func (b *Broadcaster) deliver(ctx context.Context, peer Peer, group string, events []store.OutboxEvent) error {
	for _, event := range events {
		if err := b.Delivery.Deliver(ctx, peer, event); err != nil {
			return err
		}
		// Ack only after the replica answered that it terminated the streams.
		if err := b.Store.AckOutboxGroup(ctx, event.EventID, group); err != nil {
			return err
		}
	}
	return nil
}

// Run performs passes until the context ends, backing off while any replica
// fails so a down Gateway does not spin the database.
func (b *Broadcaster) Run(ctx context.Context) error {
	delay := time.Second
	for ctx.Err() == nil {
		work, err := b.Once(ctx)
		if err == nil && work {
			delay = time.Second
			continue
		}
		if err != nil {
			delay = min(delay*2, 30*time.Second)
		} else {
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	return nil
}
