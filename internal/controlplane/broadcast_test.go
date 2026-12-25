package controlplane

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/notifications"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// flakyReplica wraps a Gateway route so one injection can make the whole
// replica unreachable without touching the other replica.
type flakyReplica struct {
	handler  http.Handler
	requests atomic.Int32
	fail     atomic.Bool
}

func (f *flakyReplica) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	if f.fail.Load() {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	f.handler.ServeHTTP(w, r)
}

// revocationReplica is a real mTLS Gateway revocation endpoint: its serving
// certificate is signed by the workload CA, it demands a client certificate and
// it authenticates that certificate through the same registry the Gap uses.
func revocationReplica(t *testing.T, h *harness, instance string) (*httptest.Server, *flakyReplica, *k8sgateway.StreamRegistry) {
	t.Helper()
	issuer, err := h.plane.authority.Issuer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	principal := "spiffe://" + testTrustDomain + "/gateway/gateway/" + instance
	certificate, _, err := issuer.IssuePeerServing(principal, &key.PublicKey, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(certificate, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(key)}))
	if err != nil {
		t.Fatal(err)
	}
	streams := k8sgateway.NewStreamRegistry()
	registry := h.store.(store.WorkloadIdentityStore)
	handler := k8sgateway.RevocationHandler{
		Identity: workloadidentity.Authenticator{Roots: h.pool, Domain: testTrustDomain, Audience: "api", Active: registry.WorkloadCertificateActive},
		Streams:  streams,
		Instance: instance,
	}
	replica := &flakyReplica{handler: handler}
	mux := http.NewServeMux()
	mux.Handle("/internal/v1/access-leases/", replica)
	server := httptest.NewUnstartedServer(mux)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: h.pool, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, replica, streams
}

func revocationEvent(t *testing.T, eventID, leaseID string) store.OutboxEvent {
	t.Helper()
	now := time.Now().UTC()
	return store.OutboxEvent{
		EventID: eventID, AggregateType: "target_access_lease", AggregateID: leaseID, Revision: 1,
		Type:      "access_lease.revoked",
		Payload:   `{"leaseId":"` + leaseID + `","executionId":"execution-1","revocationId":"revocation-` + eventID + `"}`,
		CreatedAt: now, NextAttemptAt: now,
	}
}

// TestPlaneRevocationBroadcastCutsEveryGateway proves the assembled path: the
// API's own listener identity is accepted by a Gateway replica, each replica
// terminates its streams and acknowledges independently, and a lost
// acknowledgement is replayed to that replica only.
func TestPlaneRevocationBroadcastCutsEveryGateway(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	outbox := h.store.(store.PlatformOutboxStore)
	revocations := h.store.(notifications.RevocationStore)
	gateway0, health0, streams0 := revocationReplica(t, h, "gateway-0")
	gateway1, health1, streams1 := revocationReplica(t, h, "gateway-1")
	peers, err := gatewayPeers(config.PlatformInternalConfig{TrustDomain: testTrustDomain, Gateways: []config.PlatformGatewayPeerConfig{
		{Instance: "gateway-0", Endpoint: localhostURL(t, gateway0)},
		{Instance: "gateway-1", Endpoint: localhostURL(t, gateway1)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	groups := make([]string, 0, len(peers))
	for _, peer := range peers {
		group, err := notifications.Group(peer)
		if err != nil {
			t.Fatal(err)
		}
		groups = append(groups, group)
	}
	// Both replicas have already acknowledged an earlier revocation, so this pass
	// is delivery, not onboarding watermark initialization.
	if err := outbox.EnqueueOutboxEvent(ctx, revocationEvent(t, "priming", "lease-priming")); err != nil {
		t.Fatal(err)
	}
	for _, group := range groups {
		if err := outbox.AckOutboxGroup(ctx, "priming", group); err != nil {
			t.Fatal(err)
		}
	}
	broadcast := &notifications.Broadcaster{
		Store:    revocations,
		Peers:    peers,
		Delivery: notifications.HTTPDelivery{Client: workloadClient(h.dir, h.plane.tls.CurrentClientCAs)},
	}
	if err := outbox.EnqueueOutboxEvent(ctx, revocationEvent(t, "event-1", "lease-1")); err != nil {
		t.Fatal(err)
	}
	// Both replicas hold an open exec stream and a per-lease close hook.
	closed := make([]bool, 2)
	releases := make([]func(), 0, 2)
	for i, streams := range []*k8sgateway.StreamRegistry{streams0, streams1} {
		index := i
		release, err := streams.Register("lease-1", time.Now().Add(time.Minute).UTC().Truncate(time.Second), func() { closed[index] = true })
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
	})
	work, err := broadcast.Once(ctx)
	if err != nil || !work {
		t.Fatalf("broadcast = %v, %v", work, err)
	}
	if health0.requests.Load() != 1 || health1.requests.Load() != 1 {
		t.Fatalf("requests = %d/%d, want one per replica", health0.requests.Load(), health1.requests.Load())
	}
	if !closed[0] || !closed[1] {
		t.Fatalf("streams closed = %v/%v, want both replicas to cut the stream", closed[0], closed[1])
	}
	// A revoked lease may not open a new stream: the tombstone is installed before
	// the acknowledgement is returned.
	if _, err := streams0.Register("lease-1", time.Now().Add(time.Minute).UTC().Truncate(time.Second), func() {}); err == nil {
		t.Fatal("revoked lease accepted a new stream")
	}
	acks, err := outbox.ListOutboxGroupAcks(ctx, "event-1")
	if err != nil || len(acks) != 2 {
		t.Fatalf("acks = %v, %v, want both replica groups", acks, err)
	}
	// A lost response must not acknowledge on behalf of the replica: the event is
	// replayed to it and only to it on the next pass.
	health1.fail.Store(true)
	if err := outbox.EnqueueOutboxEvent(ctx, revocationEvent(t, "event-2", "lease-2")); err != nil {
		t.Fatal(err)
	}
	if _, err := broadcast.Once(ctx); err == nil {
		t.Fatal("an unreachable replica must surface as a delivery failure")
	}
	if health0.requests.Load() != 2 || health1.requests.Load() != 2 {
		t.Fatalf("requests after failure = %d/%d, want the healthy replica to have received event-2", health0.requests.Load(), health1.requests.Load())
	}
	if acks, err := outbox.ListOutboxGroupAcks(ctx, "event-2"); err != nil || len(acks) != 1 {
		t.Fatalf("acks after failure = %v, %v, want the healthy replica only", acks, err)
	}
	health1.fail.Store(false)
	if _, err := broadcast.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if health0.requests.Load() != 2 || health1.requests.Load() != 3 {
		t.Fatalf("requests after replay = %d/%d, want only the failed replica retried", health0.requests.Load(), health1.requests.Load())
	}
	if acks, err := outbox.ListOutboxGroupAcks(ctx, "event-2"); err != nil || len(acks) != 2 {
		t.Fatalf("acks after replay = %v, %v", acks, err)
	}
	// Everything is acknowledged; a further pass has no work and sends nothing.
	if work, err := broadcast.Once(ctx); err != nil || work {
		t.Fatalf("idle pass = %v, %v", work, err)
	}
}

// localhostURL keeps the ephemeral port but uses the name the replica's listener
// certificate covers, so the client verifies the chain and the host name.
func localhostURL(t *testing.T, server *httptest.Server) string {
	t.Helper()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Host = "localhost:" + parsed.Port()
	return parsed.String()
}
