package controlapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/notifications"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type notificationPeers []notifications.Peer

func (p notificationPeers) Peers(context.Context, store.OutboxEvent) ([]notifications.Peer, error) {
	return p, nil
}

type lostNotificationResponse struct {
	real notifications.Delivery
	lost bool
}

func (d *lostNotificationResponse) Deliver(ctx context.Context, peer notifications.Peer, event store.OutboxEvent) error {
	if err := d.real.Deliver(ctx, peer, event); err != nil {
		return err
	}
	if peer.ID == "gw2" && !d.lost {
		d.lost = true
		return errors.New("injected response loss after remote revocation")
	}
	return nil
}
func TestOutboxRevocationAcrossGateways(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed_peer_first=%v", first), func(t *testing.T) { testOutboxRevocationAcrossGateways(t, first) })
	}
}
func testOutboxRevocationAcrossGateways(t *testing.T, failedFirst bool) {
	f := newFixture(t)
	db := f.store.(store.Store)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	registry := db.(store.WorkloadIdentityStore)
	apiLeaf, apiKey := f.issue(t, "spiffe://test.internal/gateway/api/api1", time.Now().Add(time.Hour))
	hash := strings.Repeat("a", 64)
	must(registry.CreateWorkloadEnrollment(ctx, store.WorkloadEnrollment{ID: "api", Principal: apiLeaf.URIs[0].String(), BootstrapHash: hash, BootstrapExpiresAt: time.Now().Add(time.Minute)}))
	must(registry.RegisterWorkloadCertificate(ctx, store.WorkloadCertificate{Fingerprint: fingerprint(apiLeaf.Raw), EnrollmentID: "api", ExpiresAt: apiLeaf.NotAfter}, hash, ""))
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{apiLeaf.Raw}, PrivateKey: apiKey}}}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	var stopped atomic.Int32
	var peers notificationPeers
	for _, id := range []string{"gw1", "gw2"} {
		streams := k8sgateway.NewStreamRegistry()
		defer streams.Close()
		release, err := streams.Register("lease", time.Now().Add(time.Minute), func() { stopped.Add(1) })
		must(err)
		defer release()
		identity := workloadidentity.Authenticator{Roots: f.h.ca, Domain: "test.internal", Audience: "gateway", Active: registry.WorkloadCertificateActive}
		server := httptest.NewUnstartedServer(k8sgateway.RevocationHandler{Identity: identity, Streams: streams, Instance: id})
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		must(err)
		principal := "spiffe://test.internal/gateway/gateway/" + id
		uri, _ := url.Parse(principal)
		template := &x509.Certificate{Subject: pkix.Name{CommonName: "test gateway"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, template, f.ca, &key.PublicKey, f.caKey)
		must(err)
		server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
		server.StartTLS()
		defer server.Close()
		peers = append(peers, notifications.Peer{ID: id, Principal: principal, Endpoint: server.URL})
	}
	outbox := db.(store.PlatformOutboxStore)
	must(outbox.EnqueueOutboxEvent(ctx, store.OutboxEvent{EventID: "revocation-event", AggregateType: "target_access_lease", AggregateID: "lease", Revision: 2, Type: "access_lease.revoked", Payload: `{"leaseId":"lease","executionId":"execution","revocationId":"revoke"}`}))
	delivery := &lostNotificationResponse{real: notifications.HTTPDelivery{Client: client}}
	if failedFirst {
		peers[0], peers[1] = peers[1], peers[0]
	}
	dispatcher := notifications.Dispatcher{Store: db.(notifications.Store), Peers: peers, Delivery: delivery, WorkerID: "api-dispatcher"}
	claimed, err := dispatcher.Once(ctx)
	if !claimed || err == nil {
		t.Fatal("lost response was not retained for retry")
	}
	acks, err := outbox.ListOutboxGroupAcks(ctx, "revocation-event")
	must(err)
	if len(acks) != 1 {
		t.Fatalf("independent acknowledgements lost: %v", acks)
	}
	event, err := outbox.GetOutboxEvent(ctx, "revocation-event")
	must(err)
	if event.DeliveredAt.Valid {
		t.Fatal("partial broadcast marked delivered")
	}
	timer := time.NewTimer(max(0, time.Until(event.NextAttemptAt)+10*time.Millisecond))
	defer timer.Stop()
	<-timer.C
	claimed, err = dispatcher.Once(ctx)
	must(err)
	if !claimed {
		t.Fatal("retry did not reclaim event")
	}
	event, err = outbox.GetOutboxEvent(ctx, "revocation-event")
	must(err)
	if !event.DeliveredAt.Valid || stopped.Load() != 2 {
		t.Fatalf("broadcast incomplete or repeated effects: %+v stopped=%d", event, stopped.Load())
	}
	acks, err = outbox.ListOutboxGroupAcks(ctx, "revocation-event")
	must(err)
	if len(acks) != 2 {
		t.Fatalf("missing Gateway acknowledgements: %v", acks)
	}
}
