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

func TestGatewayIdentityRenewalAudience(t *testing.T) {
	f := newFixture(t)
	registry := f.store.(store.WorkloadIdentityStore)
	issuer := WorkloadIssuer{Registry: registry, CA: f.ca, Signer: f.caKey, TrustDomain: "test.internal"}
	ctx := context.Background()
	enrollment, secret, err := issuer.CreateEnrollment(ctx, "gateway", "tool-executor", "worker")
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	cert, err := issuer.Enroll(ctx, enrollment.ID, secret, csr)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(cert)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(f.ledger, Config{ClientCAs: f.h.ca, TrustDomain: "test.internal", CertificateActive: registry.WorkloadCertificateActive})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "https://internal/internal/v1/workloads/"+enrollment.ID+"/certificates/renew", nil)
	request.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf, f.ca}, VerifiedChains: [][]*x509.Certificate{{leaf, f.ca}}}
	if _, err := handler.identity(request); err != nil {
		t.Fatalf("Gateway renewal rejected: %v", err)
	}
	for _, path := range []string{"/internal/v1/executions/claims", "/internal/v1/workloads/" + enrollment.ID + "/serving-certificates"} {
		other := request.Clone(ctx)
		other.URL.Path = path
		if _, err := handler.identity(other); err != errWrongAudience {
			t.Fatalf("Gateway business access accepted: %v", err)
		}
	}
	wrong, wrongSecret, err := issuer.CreateEnrollment(ctx, "gateway", "tool-executor", "other")
	if err != nil {
		t.Fatal(err)
	}
	_ = wrongSecret
	if _, err := issuer.Renew(request, wrong.ID, csr); err == nil {
		t.Fatal("renewed another enrollment")
	}
	if _, err := issuer.Renew(request, enrollment.ID, csr); err != nil {
		t.Fatal(err)
	}
	if err := registry.RevokeWorkloadEnrollment(ctx, enrollment.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := handler.identity(request); err != errUnauthenticated {
		t.Fatalf("revoked certificate accepted: %v", err)
	}
}
