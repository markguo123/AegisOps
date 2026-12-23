// Package gatewayresolver connects Gateway to the API-owned execution authority.
// Target credentials stay inside the Gateway-side adapter.
package gatewayresolver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

var (
	ErrDenied      = errors.New("SCOPE_DENIED: target access denied")
	ErrUnavailable = k8sgateway.ErrAuthorityUnavailable
)

type HTTPAuthority struct {
	Client   *http.Client
	Endpoint string
	// Principal pins the API workload identity in addition to normal TLS trust.
	Principal string
}

func (a HTTPAuthority) Authorize(ctx context.Context, leaseID string, input executioncontrol.TargetRequest) (*executioncontrol.TargetDecision, error) {
	return a.call(ctx, leaseID, "authorize", input)
}
func (a HTTPAuthority) Admit(ctx context.Context, leaseID string, input executioncontrol.DispatchAdmission) (*executioncontrol.TargetDecision, error) {
	return a.call(ctx, leaseID, "dispatch", input)
}
func (a HTTPAuthority) call(ctx context.Context, leaseID, action string, input any) (*executioncontrol.TargetDecision, error) {
	endpoint, err := url.Parse(a.Endpoint)
	principal, principalErr := url.Parse(a.Principal)
	if a.Client == nil || err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.RawPath != "" || endpoint.Path != "" && endpoint.Path != "/" || !workloadidentity.Identifier(leaseID) || principalErr != nil || principal.Scheme != "spiffe" || principal.Host == "" || principal.User != nil || principal.RawQuery != "" || principal.Fragment != "" || principal.RawPath != "" {
		return nil, ErrUnavailable
	}
	parts := strings.Split(strings.TrimPrefix(principal.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "api" || parts[1] != "api" || !workloadidentity.Identifier(parts[2]) {
		return nil, ErrUnavailable
	}
	endpoint.Path = "/internal/v1/access-leases/" + leaseID + "/" + action
	body, err := json.Marshal(input)
	if err != nil {
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, ErrUnavailable
	}
	requestID := rand.Text()
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Request-ID", requestID)
	r.Header.Set("Idempotency-Key", requestID)
	client := *a.Client
	if action == "dispatch" {
		transport, err := freshTransport(client.Transport)
		if err != nil {
			return nil, ErrUnavailable
		}
		client.Transport = transport
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(r)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	if response.TLS == nil || !response.TLS.HandshakeComplete || len(response.TLS.VerifiedChains) == 0 || len(response.TLS.PeerCertificates) == 0 {
		return nil, ErrUnavailable
	}
	identities := response.TLS.PeerCertificates[0].URIs
	if len(identities) != 1 || identities[0].String() != a.Principal {
		return nil, ErrUnavailable
	}
	if action == "dispatch" && response.StatusCode == 409 {
		return nil, k8sgateway.ErrDispatchConflict
	}
	if response.StatusCode == 401 || response.StatusCode == 403 || response.StatusCode == 404 || response.StatusCode == 409 {
		return nil, ErrDenied
	}
	if response.StatusCode != 200 {
		return nil, ErrUnavailable
	}
	var envelope struct {
		RequestID string                           `json:"requestId"`
		Data      *executioncontrol.TargetDecision `json:"data"`
		Error     json.RawMessage                  `json:"error"`
	}
	d := json.NewDecoder(io.LimitReader(response.Body, 32769))
	d.DisallowUnknownFields()
	if d.Decode(&envelope) != nil || d.Decode(new(any)) != io.EOF || envelope.RequestID != requestID || envelope.Data == nil || len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		return nil, ErrUnavailable
	}
	if envelope.Data.LeaseID != leaseID || !envelope.Data.ExpiresAt.After(time.Now()) || envelope.Data.ExpiresAt.After(time.Now().Add(120*time.Second)) {
		return nil, ErrDenied
	}
	return envelope.Data, nil
}
