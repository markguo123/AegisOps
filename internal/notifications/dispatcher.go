// Package notifications delivers API-owned outbox hints without granting access
// or carrying executable commands. Receivers always re-read authoritative state.
package notifications

import (
	"context"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"time"
)

type Peer struct{ ID, Principal, Endpoint string }
type PeerSource interface {
	Peers(context.Context, store.OutboxEvent) ([]Peer, error)
}
type Delivery interface {
	Deliver(context.Context, Peer, store.OutboxEvent) error
}
type Store interface {
	store.FencedPlatformOutboxStore
	ListOutboxGroupAcks(context.Context, string) ([]string, error)
}
type Dispatcher struct {
	Store    Store
	Peers    PeerSource
	Delivery Delivery
	WorkerID string
	Lease    time.Duration
}

func (d Dispatcher) Once(ctx context.Context) (bool, error) {
	if d.Store == nil || d.Peers == nil || d.Delivery == nil || d.WorkerID == "" {
		return false, errors.New("outbox dispatcher unavailable")
	}
	lease := d.Lease
	if lease == 0 {
		lease = 30 * time.Second
	}
	if lease < 10*time.Second || lease > 120*time.Second {
		return false, errors.New("invalid outbox lease")
	}
	event, err := d.Store.ClaimOutboxEvent(ctx, d.WorkerID, lease)
	if err != nil || event == nil {
		return false, err
	}
	deliveryCtx, cancel := context.WithDeadline(ctx, event.LeaseUntil.Time)
	defer cancel()
	peers, err := d.Peers.Peers(deliveryCtx, *event)
	if err == nil && len(peers) == 0 {
		err = errors.New("no notification recipients available")
	}
	if err == nil {
		acks, readErr := d.Store.ListOutboxGroupAcks(deliveryCtx, event.EventID)
		err = readErr
		acknowledged := make(map[string]bool, len(acks))
		for _, group := range acks {
			acknowledged[group] = true
		}
		if readErr != nil {
			return true, errors.Join(readErr, d.Store.FinishOutboxClaim(ctx, event.Fence(), false))
		}
		for _, peer := range peers {
			group, groupErr := Group(peer)
			if groupErr != nil {
				err = errors.Join(err, groupErr)
				continue
			}
			if acknowledged[group] {
				continue
			}
			peerCtx, peerCancel := context.WithTimeout(deliveryCtx, 5*time.Second)
			deliveryErr := d.Delivery.Deliver(peerCtx, peer, *event)
			peerCancel()
			if deliveryErr == nil {
				deliveryErr = d.Store.AckOutboxGroup(deliveryCtx, event.EventID, group)
				acknowledged[group] = deliveryErr == nil
			}
			err = errors.Join(err, deliveryErr)
		}
	}
	if err != nil {
		// A stale dispatcher cannot release a successor's claim or mark its work done.
		if retryErr := d.Store.FinishOutboxClaim(ctx, event.Fence(), false); retryErr != nil {
			return true, retryErr
		}
		return true, err
	}
	return true, d.Store.FinishOutboxClaim(ctx, event.Fence(), true)
}
func (d Dispatcher) Run(ctx context.Context) error {
	delay := time.Second
	for ctx.Err() == nil {
		claimed, err := d.Once(ctx)
		if err == nil && claimed {
			delay = time.Second
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if err != nil {
			delay = min(delay*2, 30*time.Second)
		} else {
			delay = time.Second
		}
	}
	return nil
}
