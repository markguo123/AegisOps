package controlapi

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

// WorkloadIssuer uses Go's X.509 implementation. The signer stays with the API
// process. Enrollment/renewal never accepts a caller-selected role or SAN.
type WorkloadIssuer struct {
	Registry     store.WorkloadIdentityStore
	CA           *x509.Certificate
	Signer       crypto.Signer
	TrustDomain  string
	RenewalRoots *x509.CertPool
}

func fingerprint(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }

func (w WorkloadIssuer) CreateEnrollment(ctx context.Context, audience, role, instance string) (store.WorkloadEnrollment, string, error) {
	if w.Registry == nil || !token(w.TrustDomain) || !token(instance) || !validServiceRole(audience) || !validServiceRole(role) {
		return store.WorkloadEnrollment{}, "", errUnauthenticated
	}
	secret := rand.Text()
	e := store.WorkloadEnrollment{ID: rand.Text(), Principal: "spiffe://" + w.TrustDomain + "/" + audience + "/" + role + "/" + instance, BootstrapHash: fingerprint([]byte(secret)), BootstrapExpiresAt: time.Now().UTC().Add(10 * time.Minute)}
	if err := w.Registry.CreateWorkloadEnrollment(ctx, e); err != nil {
		return store.WorkloadEnrollment{}, "", err
	}
	return e, secret, nil
}
func validServiceRole(value string) bool {
	switch value {
	case "api", "runtime", "tool-executor", "runner", "host-adapter", "gateway":
		return true
	}
	return false
}

// Enroll consumes the installation bootstrap token. This application service
// must be exposed only through an HTTPS enrollment route with request receipts.
func (w WorkloadIssuer) Enroll(ctx context.Context, id, bootstrap string, csrDER []byte) ([]byte, error) {
	if bootstrap == "" {
		return nil, errUnauthenticated
	}
	return w.issue(ctx, id, fingerprint([]byte(bootstrap)), "", csrDER)
}

// Renew requires an actual verified mTLS peer, including proof of its private
// key possession. A certificate supplied as an HTTP body cannot authenticate it.
func (w WorkloadIssuer) Renew(r *http.Request, id string, csrDER []byte) ([]byte, error) {
	peer, err := w.renewIdentity(r)
	if err != nil {
		return nil, err
	}
	return w.issue(r.Context(), id, "", peer, csrDER)
}
func (w WorkloadIssuer) RenewRequest(r *http.Request, key store.ExecutionRequestKey, id string, csrDER []byte) (*store.ControlAPIReceipt, error) {
	peer, err := w.renewIdentity(r)
	if err != nil {
		return nil, err
	}
	key.Principal = "workload:" + fingerprint([]byte(w.TrustDomain+"/"+id))
	key.Fingerprint = fingerprint([]byte(id + "\x00" + fingerprint(csrDER)))
	return w.issueReceipt(r.Context(), id, "", peer, csrDER, &key)
}
func (w WorkloadIssuer) renewIdentity(r *http.Request) (string, error) {
	peer := r.TLS
	if peer == nil || !peer.HandshakeComplete || len(peer.VerifiedChains) == 0 || len(peer.PeerCertificates) == 0 {
		return "", errUnauthenticated
	}
	if w.Registry == nil || w.CA == nil {
		return "", errUnauthenticated
	}
	roots := x509.NewCertPool()
	roots.AddCert(w.CA)
	if w.RenewalRoots != nil {
		roots = w.RenewalRoots.Clone()
	}
	intermediates := x509.NewCertPool()
	for _, cert := range peer.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	leaf := peer.PeerCertificates[0]
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return "", errUnauthenticated
	}
	return fingerprint(leaf.Raw), nil
}

// IssueServing signs the API's own listener certificate. The workload CA private
// key never leaves this process, so the API cannot enroll its serving identity
// over HTTP: on a fresh install there is no certificate to authenticate that
// request with. The identity is fixed to the api role and the caller supplies
// only the listener's own public key and bounded host names; no caller-selected
// role, posture or arbitrary SAN can reach this path. ServerAuth is required so
// components can verify the listener certificate, and ClientAuth keeps the same
// identity usable if it is ever presented to a peer.
func (w WorkloadIssuer) IssueServing(instance string, key crypto.Signer, dnsNames []string, ips []net.IP) ([]byte, time.Time, error) {
	if w.CA == nil || w.Signer == nil || !w.CA.IsCA || w.CA.KeyUsage&x509.KeyUsageCertSign == 0 || key == nil || !token(w.TrustDomain) || !token(instance) {
		return nil, time.Time{}, errors.New("workload signing authority unavailable")
	}
	if len(dnsNames) > 16 || len(ips) > 16 {
		return nil, time.Time{}, errors.New("invalid listener names")
	}
	for _, name := range dnsNames {
		if !token(name) {
			return nil, time.Time{}, errors.New("invalid listener name")
		}
	}
	principal := "spiffe://" + w.TrustDomain + "/api/api/" + instance
	u, err := url.Parse(principal)
	if err != nil {
		return nil, time.Time{}, errUnauthenticated
	}
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(24 * time.Hour)
	if expires.After(w.CA.NotAfter) {
		expires = w.CA.NotAfter
	}
	if !expires.After(now) || now.Before(w.CA.NotBefore) {
		return nil, time.Time{}, errors.New("workload CA requires rotation")
	}
	template := &x509.Certificate{NotBefore: now.Add(-5 * time.Second), NotAfter: expires, URIs: []*url.URL{u},
		DNSNames: append([]string(nil), dnsNames...), IPAddresses: append([]net.IP(nil), ips...),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, w.CA, key.Public(), w.Signer)
	if err != nil {
		return nil, time.Time{}, errors.New("workload serving certificate signing failed")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), expires, nil
}

// IssuePeerServing signs a listener certificate for an already enrolled
// component (V5 S1: the exec Gateway serves worker exec and API revocations).
// Only the CSR public key is used; the DNS names come from the operator
// allowlist, so a workload can never claim the dial name of another component.
// The certificate carries ServerAuth only: it is a listener credential, never a
// workload identity, and must not be accepted by Authenticate.
func (w WorkloadIssuer) IssuePeerServing(principal string, publicKey any, dnsNames []string) ([]byte, time.Time, error) {
	if w.CA == nil || w.Signer == nil || !w.CA.IsCA || w.CA.KeyUsage&x509.KeyUsageCertSign == 0 || publicKey == nil {
		return nil, time.Time{}, errors.New("workload signing authority unavailable")
	}
	if len(dnsNames) == 0 || len(dnsNames) > 16 {
		return nil, time.Time{}, errors.New("invalid listener names")
	}
	for _, name := range dnsNames {
		if !token(name) {
			return nil, time.Time{}, errors.New("invalid listener name")
		}
	}
	u, err := url.Parse(principal)
	if err != nil || u.Scheme != "spiffe" || u.Host != w.TrustDomain || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return nil, time.Time{}, errUnauthenticated
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 3 || !validServiceRole(parts[0]) || !validServiceRole(parts[1]) || !token(parts[2]) {
		return nil, time.Time{}, errUnauthenticated
	}
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(24 * time.Hour)
	if expires.After(w.CA.NotAfter) {
		expires = w.CA.NotAfter
	}
	if !expires.After(now) || now.Before(w.CA.NotBefore) {
		return nil, time.Time{}, errors.New("workload CA requires rotation")
	}
	template := &x509.Certificate{NotBefore: now.Add(-5 * time.Second), NotAfter: expires, URIs: []*url.URL{u},
		DNSNames: append([]string(nil), dnsNames...), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, w.CA, publicKey, w.Signer)
	if err != nil {
		return nil, time.Time{}, errors.New("workload listener certificate signing failed")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), expires, nil
}

func (w WorkloadIssuer) issue(ctx context.Context, id, bootstrapHash, renewFingerprint string, csrDER []byte) ([]byte, error) {
	receipt, err := w.issueReceipt(ctx, id, bootstrapHash, renewFingerprint, csrDER, nil)
	if err != nil {
		return nil, err
	}
	return []byte(receipt.CertificatePEM), nil
}

func (w WorkloadIssuer) EnrollRequest(ctx context.Context, key store.ExecutionRequestKey, id, bootstrap string, csrDER []byte) (*store.ControlAPIReceipt, error) {
	if bootstrap == "" {
		return nil, errUnauthenticated
	}
	key.Fingerprint = fingerprint([]byte(id + "\x00" + fingerprint([]byte(bootstrap)) + "\x00" + fingerprint(csrDER)))
	key.Principal = "bootstrap:" + fingerprint([]byte(w.TrustDomain+"/"+id))
	return w.issueReceipt(ctx, id, fingerprint([]byte(bootstrap)), "", csrDER, &key)
}

func (w WorkloadIssuer) issueReceipt(ctx context.Context, id, bootstrapHash, renewFingerprint string, csrDER []byte, key *store.ExecutionRequestKey) (*store.ControlAPIReceipt, error) {
	if w.Registry == nil || w.CA == nil || w.Signer == nil || !w.CA.IsCA || w.CA.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, errors.New("workload signing authority unavailable")
	}
	if len(csrDER) == 0 || len(csrDER) > 32<<10 {
		return nil, errors.New("invalid workload certificate request")
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil || csr.CheckSignature() != nil {
		return nil, errors.New("invalid workload certificate request")
	}
	e, err := w.Registry.GetWorkloadEnrollment(ctx, id)
	if err != nil {
		return nil, err
	}
	if e.RevokedAt.Valid {
		return nil, errUnauthenticated
	}
	if bootstrapHash != "" {
		if e.BootstrapHash != bootstrapHash || !e.BootstrapExpiresAt.After(time.Now()) {
			return nil, errUnauthenticated
		}
	} else {
		cert, err := w.Registry.GetWorkloadCertificate(ctx, renewFingerprint)
		if err != nil {
			return nil, err
		}
		if cert.EnrollmentID != e.ID || !cert.ExpiresAt.After(time.Now()) {
			return nil, errUnauthenticated
		}
	}
	if key != nil {
		if receipt, err := w.Registry.ReadExecutionRequest(ctx, *key); err != nil || receipt != nil {
			return receipt, err
		}
	}
	u, err := url.Parse(e.Principal)
	if err != nil || u.Scheme != "spiffe" || u.Host != w.TrustDomain || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return nil, errUnauthenticated
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 3 || !validServiceRole(parts[0]) || !validServiceRole(parts[1]) || !token(parts[2]) {
		return nil, errUnauthenticated
	}
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(24 * time.Hour)
	if expires.After(w.CA.NotAfter) {
		expires = w.CA.NotAfter
	}
	if !expires.After(now) || now.Before(w.CA.NotBefore) {
		return nil, errors.New("workload CA requires rotation")
	}
	// Ignore all CSR subject/extensions/SANs. Only the proven public key is used.
	template := &x509.Certificate{NotBefore: now.Add(-5 * time.Second), NotAfter: expires, URIs: []*url.URL{u}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, w.CA, csr.PublicKey, w.Signer)
	if err != nil {
		return nil, errors.New("workload certificate signing failed")
	}
	cert := store.WorkloadCertificate{Fingerprint: fingerprint(der), EnrollmentID: id, ExpiresAt: expires}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if key != nil {
		return w.Registry.RegisterWorkloadCertificateRequest(ctx, *key, cert, bootstrapHash, renewFingerprint, string(certificatePEM))
	}
	if err := w.Registry.RegisterWorkloadCertificate(ctx, cert, bootstrapHash, renewFingerprint); err != nil {
		return nil, err
	}
	return &store.ControlAPIReceipt{StatusCode: 201, CertificatePEM: string(certificatePEM)}, nil
}
