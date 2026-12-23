// Package workloadidentity verifies internal workload identities independently
// of the API, Gateway and their business protocols.
package workloadidentity

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

type Identity struct{ Principal, Role, Instance string }
type CertificateActive func(context.Context, string) (bool, error)

var ErrUnauthenticated = errors.New("inactive or invalid workload identity")
var ErrWrongAudience = errors.New("workload identity targets a different service")

type Authenticator struct {
	Roots            *x509.CertPool
	CurrentRoots     func(context.Context) (*x509.CertPool, error)
	Domain, Audience string
	Active           CertificateActive
}

func (a Authenticator) Authenticate(ctx context.Context, state *tls.ConnectionState) (Identity, error) {
	if state == nil || !state.HandshakeComplete || len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return Identity{}, ErrUnauthenticated
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	roots := a.Roots
	if a.CurrentRoots != nil {
		var err error
		roots, err = a.CurrentRoots(ctx)
		if err != nil {
			return Identity{}, err
		}
	}
	if roots == nil || a.Active == nil || !Identifier(a.Domain) || !Identifier(a.Audience) {
		return Identity{}, errors.New("internal workload authority unavailable")
	}
	leaf := state.PeerCertificates[0]
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: time.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil || len(leaf.URIs) != 1 {
		return Identity{}, ErrUnauthenticated
	}
	uri := leaf.URIs[0]
	parts := strings.Split(strings.TrimPrefix(uri.Path, "/"), "/")
	if uri.Scheme != "spiffe" || uri.Host != a.Domain || uri.User != nil || uri.RawQuery != "" || uri.Fragment != "" || uri.RawPath != "" || len(parts) != 3 || !Identifier(parts[0]) || !Identifier(parts[1]) || !Identifier(parts[2]) {
		return Identity{}, ErrUnauthenticated
	}
	sum := sha256.Sum256(leaf.Raw)
	active, err := a.Active(ctx, hex.EncodeToString(sum[:]))
	if err != nil {
		return Identity{}, err
	}
	if !active {
		return Identity{}, ErrUnauthenticated
	}
	if parts[0] != a.Audience {
		return Identity{}, ErrWrongAudience
	}
	return Identity{Principal: uri.String(), Role: parts[1], Instance: parts[2]}, nil
}
func Identifier(value string) bool {
	if len(value) == 0 || len(value) > 128 || value == "." || value == ".." {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}
