package notifications

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

type fakeBroadcastStore struct {
	mu     sync.Mutex
	events []store.OutboxEvent
	groups map[string]bool
	acks   map[string]map[string]bool
}

func newFakeBroadcastStore(events ...store.OutboxEvent) *fakeBroadcastStore {
	return &fakeBroadcastStore{events: events, groups: map[string]bool{}, acks: map[string]map[string]bool{}}
}

func (f *fakeBroadcastStore) ListGatewayRevocations(_ context.Context, group string, limit int) ([]store.OutboxEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var pending []store.OutboxEvent
	for _, event := range f.events {
		if !f.acks[group][event.EventID] {
			pending = append(pending, event)
		}
	}
	if len(pending) > limit {
		pending = pending[:limit]
	}
	return pending, nil
}

func (f *fakeBroadcastStore) AckOutboxGroup(_ context.Context, eventID, group string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.acks[group] == nil {
		f.acks[group] = map[string]bool{}
	}
	f.acks[group][eventID] = true
	f.groups[group] = true
	return nil
}

func (f *fakeBroadcastStore) OutboxGroupAcksExist(_ context.Context, group string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.groups[group] {
		return true, nil
	}
	return len(f.acks[group]) > 0, nil
}

func (f *fakeBroadcastStore) acked(eventID, group string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acks[group][eventID]
}

type fakeDelivery struct {
	mu        sync.Mutex
	delivered []string
	fail      map[string]bool
}

func (d *fakeDelivery) Deliver(_ context.Context, peer Peer, event store.OutboxEvent) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := peer.ID + "/" + event.EventID
	if d.fail[key] {
		return errors.New("replica unreachable")
	}
	d.delivered = append(d.delivered, key)
	return nil
}

func revocation(eventID string) store.OutboxEvent {
	return store.OutboxEvent{
		EventID: eventID, Type: "access_lease.revoked", AggregateType: "target_access_lease", AggregateID: "lease",
		Payload: `{"leaseId":"lease","executionId":"execution","revocationId":"revocation"}`,
	}
}

func peers(ids ...string) []Peer {
	out := make([]Peer, 0, len(ids))
	for _, id := range ids {
		out = append(out, Peer{ID: id, Principal: "spiffe://aegisops.internal/gateway/gateway/" + id, Endpoint: "https://" + id + ".gateway.aegisops.internal:9444"})
	}
	return out
}

func TestBroadcasterDeliversToEveryReplica(t *testing.T) {
	fake := newFakeBroadcastStore(revocation("event-1"))
	// Both replicas have acknowledged earlier events, so neither is onboarding.
	fake.groups["gateway:"] = false
	for _, peer := range peers("gateway-0", "gateway-1") {
		group, err := Group(peer)
		if err != nil {
			t.Fatal(err)
		}
		fake.groups[group] = true
	}
	delivery := &fakeDelivery{}
	broadcast := &Broadcaster{Store: fake, Peers: peers("gateway-0", "gateway-1"), Delivery: delivery}
	work, err := broadcast.Once(context.Background())
	if err != nil || !work {
		t.Fatalf("pass = %v, %v", work, err)
	}
	if len(delivery.delivered) != 2 {
		t.Fatalf("delivered = %v, want one per replica", delivery.delivered)
	}
	for _, peer := range peers("gateway-0", "gateway-1") {
		group, _ := Group(peer)
		if !fake.acked("event-1", group) {
			t.Fatalf("replica %s did not acknowledge the revocation", peer.ID)
		}
	}
	// Nothing is left to send, and a single replica's ack does not make the event
	// disappear for the other one.
	work, err = broadcast.Once(context.Background())
	if err != nil || work {
		t.Fatalf("second pass = %v, %v", work, err)
	}
}

func TestBroadcasterReplaysLostAcknowledgement(t *testing.T) {
	fake := newFakeBroadcastStore(revocation("event-1"), revocation("event-2"), revocation("event-3"))
	delivery := &fakeDelivery{fail: map[string]bool{"gateway-1/event-2": true}}
	targets := peers("gateway-0", "gateway-1")
	group0, _ := Group(targets[0])
	group1, _ := Group(targets[1])
	fake.groups[group0] = true
	fake.groups[group1] = true
	broadcast := &Broadcaster{Store: fake, Peers: targets, Delivery: delivery}
	if _, err := broadcast.Once(context.Background()); err == nil {
		t.Fatal("a failed replica must be reported")
	}
	// Ordering per replica: the failed event stops the pass, so event-3 is not sent
	// to gateway-1 ahead of the revocation it has not applied yet.
	sent := map[string]bool{}
	for _, key := range delivery.delivered {
		sent[key] = true
	}
	if !sent["gateway-0/event-3"] || sent["gateway-1/event-3"] || fake.acked("event-2", group1) || fake.acked("event-3", group1) {
		t.Fatalf("failed replica advanced past the lost acknowledgement: %v", delivery.delivered)
	}
	delete(delivery.fail, "gateway-1/event-2")
	delivery.delivered = nil
	if _, err := broadcast.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Only the replica that missed the acknowledgement is replayed; the other one
	// stays acknowledged and receives nothing.
	if len(delivery.delivered) != 2 || delivery.delivered[0] != "gateway-1/event-2" || delivery.delivered[1] != "gateway-1/event-3" {
		t.Fatalf("replay = %v, want gateway-1 to catch up from event-2", delivery.delivered)
	}
	if !fake.acked("event-3", group1) {
		t.Fatal("replayed revocation was not acknowledged")
	}
}

func TestBroadcasterNeverAcknowledgesUndeliveredFirstRevocation(t *testing.T) {
	fake := newFakeBroadcastStore(revocation("event-1"))
	delivery := &fakeDelivery{fail: map[string]bool{"gateway-0/event-1": true}}
	target := peers("gateway-0")
	group, _ := Group(target[0])
	broadcast := &Broadcaster{Store: fake, Peers: target, Delivery: delivery}
	if _, err := broadcast.Once(context.Background()); err == nil {
		t.Fatal("failed first delivery ignored")
	}
	if fake.acked("event-1", group) {
		t.Fatal("undelivered first revocation acknowledged")
	}
	delete(delivery.fail, "gateway-0/event-1")
	if _, err := broadcast.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !fake.acked("event-1", group) || len(delivery.delivered) != 1 {
		t.Fatal("first revocation not delivered before acknowledgement")
	}
}
