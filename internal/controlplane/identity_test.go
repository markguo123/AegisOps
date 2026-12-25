package controlplane

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

// TestPublishListenerIdentityRenewsEnrollment keeps one enrollment across a
// listener certificate renewal: the API must stay the same peer identity for
// Gateway replicas, otherwise every renewal would look like a new component.
func TestPublishListenerIdentityRenewsEnrollment(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	registry := h.store.(store.WorkloadIdentityStore)
	certPath := filepath.Join(h.dir, servingCertFile)
	oldFingerprint := fingerprintOf(certPath)
	if oldFingerprint == "" {
		t.Fatal("listener certificate was not registered")
	}
	active, err := registry.WorkloadCertificateActive(ctx, oldFingerprint)
	if err != nil || !active {
		t.Fatalf("listener identity active = %v, %v", active, err)
	}
	previous, err := registry.GetWorkloadCertificate(ctx, oldFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := h.plane.authority.Issuer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key, err := loadOrCreateKey(filepath.Join(h.dir, servingKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	certificate, _, err := issuer.IssueServing(h.plane.instance, key, h.plane.spec.dnsNames, h.plane.spec.ips)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishListenerIdentity(ctx, registry, testTrustDomain, h.plane.instance, certificate, oldFingerprint); err != nil {
		t.Fatal(err)
	}
	renewedFingerprint := fingerprintOfCertificate(certificate)
	if renewedFingerprint == "" {
		t.Fatal("renewed certificate could not be parsed")
	}
	renewed, err := registry.GetWorkloadCertificate(ctx, renewedFingerprint)
	if err != nil {
		t.Fatalf("renewed identity was not registered: %v", err)
	}
	if renewed.EnrollmentID != previous.EnrollmentID {
		t.Fatalf("renewal switched enrollment %q -> %q", previous.EnrollmentID, renewed.EnrollmentID)
	}
	if active, err := registry.WorkloadCertificateActive(ctx, renewed.Fingerprint); err != nil || !active {
		t.Fatalf("renewed identity active = %v, %v", active, err)
	}
	if err := registry.RevokeWorkloadEnrollment(ctx, renewed.EnrollmentID); err != nil {
		t.Fatal(err)
	}
	if err := publishListenerIdentity(ctx, registry, testTrustDomain, h.plane.instance, certificate, oldFingerprint); err == nil {
		t.Fatal("revoked enrollment resurrected by listener renewal")
	}
	if active, err := registry.WorkloadCertificateActive(ctx, renewed.Fingerprint); err != nil || active {
		t.Fatalf("revoked certificate active=%v err=%v", active, err)
	}
}
