package controlapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestWorkloadIssuerLifecycle(t *testing.T) {
	f := newFixture(t)
	registry := f.store.(store.WorkloadIdentityStore)
	issuer := WorkloadIssuer{Registry: registry, CA: f.ca, Signer: f.caKey, TrustDomain: "test.internal"}
	ctx := context.Background()
	e, secret, err := issuer.CreateEnrollment(ctx, "api", "tool-executor", "worker")
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	forged, _ := url.Parse("spiffe://test.internal/api/api/administrator")
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{URIs: []*url.URL{forged}}, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := issuer.Enroll(ctx, e.ID, "wrong-token", csr); err == nil {
		t.Fatal("invalid bootstrap accepted")
	}
	issued, err := issuer.Enroll(ctx, e.ID, secret, csr)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(issued)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != e.Principal || leaf.NotAfter.After(time.Now().Add(24*time.Hour)) {
		t.Fatal("CSR replaced enrollment identity")
	}
	active, err := registry.WorkloadCertificateActive(ctx, fingerprint(leaf.Raw))
	if err != nil || !active {
		t.Fatalf("%v %v", active, err)
	}
	if _, err := issuer.Enroll(ctx, e.ID, secret, csr); err == nil {
		t.Fatal("bootstrap replayed")
	}
	request := httptest.NewRequest("POST", "https://internal/renew", nil)
	if _, err := issuer.Renew(request, e.ID, csr); err == nil {
		t.Fatal("certificate body authenticated renewal")
	}
	request.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf, f.ca}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
	handler, err := New(f.ledger, Config{ClientCAs: f.h.ca, TrustDomain: "test.internal", CertificateActive: registry.WorkloadCertificateActive})
	if err != nil {
		t.Fatal(err)
	}
	claimRequest := f.request(claimBody, "registered-claim", "/internal/v1/executions/claims")
	claimRequest.TLS = request.TLS
	if result := perform(handler, claimRequest); result.Code != 204 {
		t.Fatalf("registered identity rejected: %d %s", result.Code, result.Body)
	}
	if _, err := issuer.Renew(request, e.ID, csr); err != nil {
		t.Fatal(err)
	}
	if err := registry.RevokeWorkloadEnrollment(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	claimRequest = f.request(claimBody, "revoked-claim", "/internal/v1/executions/claims")
	claimRequest.TLS = request.TLS
	if result := perform(handler, claimRequest); result.Code != 401 {
		t.Fatalf("revoked identity accepted: %d %s", result.Code, result.Body)
	}
	if _, err := issuer.Renew(request, e.ID, csr); err == nil {
		t.Fatal("revoked enrollment renewed")
	}
}
