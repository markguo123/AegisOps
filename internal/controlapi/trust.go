package controlapi

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"

	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// TrustStore exposes only the public trust anchors of the workload CA. It gives
// a component that must verify peers (the exec Gateway) the current bundle
// without any signing ability: unlike AuthorityProvider it cannot issue, rotate
// or retire a CA. The private key never leaves encrypted platform settings.
type TrustStore struct {
	Settings store.SettingsStore
	Cipher   settings.SecretCipher
}

// TrustBundle returns the PEM bundle of currently trusted anchors, including a
// staged rotation anchor. The read is uncached so a rotation is observed on the
// next maintenance pass instead of after a restart.
func (t TrustStore) TrustBundle(ctx context.Context) ([]byte, error) {
	state, _, err := loadCAState(ctx, t.Settings, t.Cipher)
	if err != nil {
		return nil, err
	}
	if len(state.Roots) == 0 {
		return nil, errors.New("workload CA trust anchors unavailable")
	}
	var bundle []byte
	for _, der := range state.Roots {
		if _, err := x509.ParseCertificate(der); err != nil {
			return nil, errors.New("invalid workload trust anchor")
		}
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return bundle, nil
}
