package controlapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http/httptest"
	"testing"
)

func TestPersistentCAAndRotation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// newFixture's canonical store and registry are backed by the same real DB.
	db := f.store.(store.Store)
	cipher, err := cluster.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	provider := AuthorityProvider{Settings: db.Settings(), Registry: db.(store.WorkloadIdentityStore), Cipher: cipher, TrustDomain: "test.internal"}
	if err := provider.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := provider.Issuer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	reloaded, err := provider.Issuer(ctx)
	if err != nil || !bytes.Equal(first.CA.Raw, reloaded.CA.Raw) {
		t.Fatal("initialization replaced persistent CA")
	}
	row, err := db.Settings().Get(ctx, caGroup, caSetting)
	if err != nil || !row.Sensitive || !bytes.HasPrefix([]byte(row.Value), []byte("v1:")) {
		t.Fatal("CA was not encrypted")
	}
	e, secret, err := first.CreateEnrollment(ctx, "api", "tool-executor", "worker")
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	leafPEM, err := first.Enroll(ctx, e.ID, secret, csr)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(leafPEM)
	leaf, _ := x509.ParseCertificate(block.Bytes)
	if err := provider.PrepareRotation(ctx); err != nil {
		t.Fatal(err)
	}
	staged, err := provider.Issuer(ctx)
	if err != nil || !bytes.Equal(staged.CA.Raw, first.CA.Raw) {
		t.Fatal("staging changed active signer")
	}
	bundle, err := provider.TrustBundle(ctx)
	if err != nil || bytes.Count(bundle, []byte("BEGIN CERTIFICATE")) != 2 {
		t.Fatal("overlapping trust bundle missing")
	}
	if err := provider.ActivateRotation(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := provider.Issuer(ctx)
	if err != nil || bytes.Equal(active.CA.Raw, first.CA.Raw) {
		t.Fatal("signer did not rotate")
	}
	request := httptest.NewRequest("POST", "https://internal/renew", nil)
	request.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{leaf, first.CA}, VerifiedChains: [][]*x509.Certificate{{leaf, first.CA}}}
	if _, err := active.Renew(request, e.ID, csr); err != nil {
		t.Fatalf("old trust anchor could not renew: %v", err)
	}
	if err := provider.RetireOldRoots(ctx); err == nil {
		t.Fatal("removed old trust before certificates expired")
	}
	wrong, _ := cluster.NewCipher(bytes.Repeat([]byte{8}, 32))
	provider.Cipher = wrong
	if err := provider.Initialize(ctx); err == nil {
		t.Fatal("unreadable CA was silently replaced")
	}
}
