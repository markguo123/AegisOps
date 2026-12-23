package controlapi

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

const caGroup = "internal.workload"
const caSetting = "certificate_authority"

var ErrCARotationConflict = errors.New("workload CA state changed or overlap period incomplete")

type caKeyPair struct {
	Certificate []byte
	Key         []byte
}
type caState struct {
	Active      caKeyPair
	Pending     *caKeyPair
	Roots       [][]byte
	ActivatedAt time.Time
}

// AuthorityProvider reuses the platform's encrypted settings and CAS storage.
// Each request reloads the active signer so API replicas observe activation.
type AuthorityProvider struct {
	Settings    store.SettingsStore
	Registry    store.WorkloadIdentityStore
	Cipher      settings.SecretCipher
	TrustDomain string
}

func (p AuthorityProvider) load(ctx context.Context) (caState, string, error) {
	if p.Settings == nil || p.Registry == nil || p.Cipher == nil || !token(p.TrustDomain) {
		return caState{}, "", errors.New("workload CA storage unavailable")
	}
	return loadCAState(ctx, p.Settings, p.Cipher)
}

// loadCAState decrypts the stored CA state. Both the issuer and the read-only
// trust reader use it so every component observes the same anchors.
func loadCAState(ctx context.Context, settingsStore store.SettingsStore, cipher settings.SecretCipher) (caState, string, error) {
	if settingsStore == nil || cipher == nil {
		return caState{}, "", errors.New("workload CA storage unavailable")
	}
	row, err := settingsStore.Get(ctx, caGroup, caSetting)
	if err != nil {
		return caState{}, "", err
	}
	bytes, err := cipher.Decrypt(row.Value)
	if err != nil {
		return caState{}, "", errors.New("workload CA decryption failed")
	}
	var state caState
	if err := json.Unmarshal(bytes, &state); err != nil {
		return caState{}, "", errors.New("invalid encrypted workload CA state")
	}
	return state, row.Value, nil
}
func (p AuthorityProvider) save(ctx context.Context, state caState, previous string) error {
	bytes, err := json.Marshal(state)
	if err != nil {
		return err
	}
	encoded, err := p.Cipher.Encrypt(bytes)
	if err != nil {
		return errors.New("workload CA encryption failed")
	}
	ok, err := p.Settings.CompareAndSet(ctx, &store.Settings{Group: caGroup, Key: caSetting, Value: encoded, Sensitive: true}, previous)
	if errors.Is(err, store.ErrExists) || err == nil && !ok {
		return ErrCARotationConflict
	}
	return err
}
func generateCA() (caKeyPair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return caKeyPair{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	template := &x509.Certificate{Subject: pkix.Name{CommonName: "AegisOps internal workload CA"}, NotBefore: now.Add(-5 * time.Second), NotAfter: now.AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return caKeyPair{}, err
	}
	encodedKey, err := x509.MarshalPKCS8PrivateKey(key)
	return caKeyPair{Certificate: certificate, Key: encodedKey}, err
}

// Initialize never replaces an existing CA, including an unreadable one.
func (p AuthorityProvider) Initialize(ctx context.Context) error {
	if _, _, err := p.load(ctx); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	pair, err := generateCA()
	if err != nil {
		return err
	}
	err = p.save(ctx, caState{Active: pair, Roots: [][]byte{pair.Certificate}}, "")
	if errors.Is(err, ErrCARotationConflict) {
		_, _, err = p.load(ctx)
	}
	return err
}

// PrepareRotation publishes both trust anchors while keeping the old signer.
// The installer distributes TrustBundle before invoking ActivateRotation.
func (p AuthorityProvider) PrepareRotation(ctx context.Context) error {
	state, previous, err := p.load(ctx)
	if err != nil {
		return err
	}
	if state.Pending != nil {
		return nil
	}
	pair, err := generateCA()
	if err != nil {
		return err
	}
	state.Pending = &pair
	state.Roots = append(state.Roots, pair.Certificate)
	return p.save(ctx, state, previous)
}
func (p AuthorityProvider) ActivateRotation(ctx context.Context) error {
	state, previous, err := p.load(ctx)
	if err != nil {
		return err
	}
	if state.Pending == nil {
		return ErrCARotationConflict
	}
	state.Active = *state.Pending
	state.Pending = nil
	state.ActivatedAt = time.Now().UTC()
	return p.save(ctx, state, previous)
}

// RetireOldRoots waits for the maximum certificate lifetime plus the bounded
// issuance request duration. It refuses to discard a staged trust anchor.
func (p AuthorityProvider) RetireOldRoots(ctx context.Context) error {
	state, previous, err := p.load(ctx)
	if err != nil {
		return err
	}
	if state.Pending != nil || state.ActivatedAt.IsZero() || time.Now().Before(state.ActivatedAt.Add(24*time.Hour+5*time.Second)) {
		return ErrCARotationConflict
	}
	state.Roots = [][]byte{state.Active.Certificate}
	return p.save(ctx, state, previous)
}
func (p AuthorityProvider) issuer(ctx context.Context) (WorkloadIssuer, []byte, error) {
	state, _, err := p.load(ctx)
	if err != nil {
		return WorkloadIssuer{}, nil, err
	}
	ca, err := x509.ParseCertificate(state.Active.Certificate)
	if err != nil {
		return WorkloadIssuer{}, nil, errors.New("invalid workload CA")
	}
	private, err := x509.ParsePKCS8PrivateKey(state.Active.Key)
	if err != nil {
		return WorkloadIssuer{}, nil, errors.New("invalid workload signer")
	}
	signer, ok := private.(crypto.Signer)
	if !ok {
		return WorkloadIssuer{}, nil, errors.New("unsupported workload signer")
	}
	roots := x509.NewCertPool()
	var bundle []byte
	for _, der := range state.Roots {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return WorkloadIssuer{}, nil, errors.New("invalid workload trust anchor")
		}
		roots.AddCert(cert)
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return WorkloadIssuer{Registry: p.Registry, CA: ca, Signer: signer, TrustDomain: p.TrustDomain, RenewalRoots: roots}, bundle, nil
}
func (p AuthorityProvider) TrustBundle(ctx context.Context) ([]byte, error) {
	_, bundle, err := p.issuer(ctx)
	return bundle, err
}
func (p AuthorityProvider) CurrentClientCAs(ctx context.Context) (*x509.CertPool, error) {
	issuer, err := p.Issuer(ctx)
	if err != nil {
		return nil, err
	}
	return issuer.RenewalRoots.Clone(), nil
}
func (p AuthorityProvider) Issuer(ctx context.Context) (WorkloadIssuer, error) {
	issuer, _, err := p.issuer(ctx)
	return issuer, err
}
