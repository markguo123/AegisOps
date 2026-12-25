package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

// publishListenerIdentity registers the internal listener certificate as an
// active workload identity of this API instance.
//
// The listener certificate is issued in-process by the workload CA, so it only
// becomes a usable peer identity once the same store that answers
// WorkloadCertificateActive knows its fingerprint. Without this step the API
// could serve mTLS but no Gateway would accept it as the revocation peer:
// Authenticate verifies the chain and then requires the presented certificate to
// be active, which is what makes revocation of a compromised identity effective.
func publishListenerIdentity(ctx context.Context, registry store.WorkloadIdentityStore, trustDomain, instance string, certificate []byte, previousFingerprint string) error {
	leaf := leafOf(certificate)
	if leaf == nil {
		return errors.New("invalid internal listener certificate")
	}
	sum := sha256.Sum256(leaf.Raw)
	fingerprint := hex.EncodeToString(sum[:])
	active, err := registry.WorkloadCertificateActive(ctx, fingerprint)
	if err != nil {
		return err
	}
	if active {
		return nil
	}
	record := store.WorkloadCertificate{Fingerprint: fingerprint, ExpiresAt: leaf.NotAfter}
	// Renewal keeps the same enrollment: RegisterWorkloadCertificate accepts a
	// previously live fingerprint from the same enrollment instead of a bootstrap.
	if previousFingerprint != "" {
		if previous, err := registry.GetWorkloadCertificate(ctx, previousFingerprint); err == nil && previous != nil && previous.EnrollmentID != "" {
			record.EnrollmentID = previous.EnrollmentID
			err := registry.RegisterWorkloadCertificate(ctx, record, "", previousFingerprint)
			if err == nil {
				return nil
			}
			// A revoked enrollment must not be resurrected under a fresh ID.
			// Registration conflicts require explicit lifecycle recovery rather
			// than silently turning a denied renewal into a new bootstrap.
			return err
		}
	}
	// First issuance, or the previous enrollment is gone/expired: enroll again.
	// The bootstrap secret is generated and consumed here; it never leaves memory,
	// and the enrollment is immediately usable only for this certificate.
	secret := rand.Text()
	hashed := sha256.Sum256([]byte(secret))
	enrollment := store.WorkloadEnrollment{
		ID:                 rand.Text(),
		Principal:          "spiffe://" + trustDomain + "/api/api/" + instance,
		BootstrapHash:      hex.EncodeToString(hashed[:]),
		BootstrapExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	}
	if err := registry.CreateWorkloadEnrollment(ctx, enrollment); err != nil {
		return err
	}
	record.EnrollmentID = enrollment.ID
	return registry.RegisterWorkloadCertificate(ctx, record, enrollment.BootstrapHash, "")
}

// workloadClient dials peer components with this API's own listener identity.
// Every connection loads the current CA bundle from the dynamically reloaded
// file and the current listener key pair, so half-life renewal and a CA rotation
// are observed without a restart. Standard verification is kept (no skipped
// checks): the endpoint host must be covered by the replica's listener
// certificate, and HTTPDelivery additionally pins the responder's SPIFFE identity.
func workloadClient(dir string, roots func(context.Context) (*x509.CertPool, error)) *http.Client {
	certFile, keyFile := filepath.Join(dir, servingCertFile), filepath.Join(dir, servingKeyFile)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		pool, err := roots(ctx)
		if err != nil {
			return nil, err
		}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			ServerName:   host,
			RootCAs:      pool,
			Certificates: []tls.Certificate{pair},
		}}
		return dialer.DialContext(ctx, network, addr)
	}
	return &http.Client{Transport: &http.Transport{DialTLSContext: dial, TLSHandshakeTimeout: 5 * time.Second}, Timeout: 10 * time.Second}
}

// leafOf parses one PEM certificate.
func leafOf(encoded []byte) *x509.Certificate {
	block, _ := pem.Decode(encoded)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}

// fingerprintOf returns the fingerprint of an installed certificate, or "" when
// it is missing or unreadable.
func fingerprintOf(path string) string {
	encoded, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return fingerprintOfCertificate(encoded)
}

// fingerprintOfCertificate is the identity registry key for one certificate.
func fingerprintOfCertificate(encoded []byte) string {
	leaf := leafOf(encoded)
	if leaf == nil {
		return ""
	}
	sum := sha256.Sum256(leaf.Raw)
	return hex.EncodeToString(sum[:])
}
