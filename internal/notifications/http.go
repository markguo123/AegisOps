package notifications

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func Group(peer Peer) (string, error) {
	u, err := url.Parse(peer.Principal)
	if err != nil {
		return "", errors.New("invalid notification peer")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if u.Scheme != "spiffe" || u.Host == "" || len(parts) != 3 || parts[2] != peer.ID || !workloadidentity.Identifier(peer.ID) || (parts[1] != "gateway" && parts[1] != "api" && parts[1] != "runtime") {
		return "", errors.New("invalid notification peer identity")
	}
	sum := sha256.Sum256([]byte(u.Host + "/" + parts[1] + "/" + peer.ID))
	return parts[1] + ":" + hex.EncodeToString(sum[:]), nil
}

type HTTPDelivery struct{ Client *http.Client }

func (d HTTPDelivery) Deliver(ctx context.Context, peer Peer, event store.OutboxEvent) error {
	if d.Client == nil {
		return errors.New("notification HTTP client unavailable")
	}
	if _, err := Group(peer); err != nil {
		return err
	}
	endpoint, err := url.Parse(peer.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "" && endpoint.Path != "/" {
		return errors.New("invalid internal notification endpoint")
	}
	var payload any
	revocation := event.Type == "access_lease.revoked"
	if revocation {
		var target struct {
			LeaseID      string `json:"leaseId"`
			ExecutionID  string `json:"executionId"`
			RevocationID string `json:"revocationId"`
		}
		if json.Unmarshal([]byte(event.Payload), &target) != nil || !workloadidentity.Identifier(target.LeaseID) || !workloadidentity.Identifier(target.ExecutionID) || !workloadidentity.Identifier(target.RevocationID) {
			return errors.New("invalid persisted revocation")
		}
		endpoint.Path = "/internal/v1/access-leases/" + target.LeaseID + "/revoke"
		payload = map[string]any{"executionId": target.ExecutionID, "revocationId": target.RevocationID, "reason": "access_revoked"}
	} else {
		endpoint.Path = "/internal/v1/notifications"
		payload = map[string]any{"eventId": event.EventID, "aggregateType": event.AggregateType, "aggregateId": event.AggregateID, "revision": event.Revision, "type": event.Type}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, "POST", endpoint.String(), bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", event.EventID)
	request.Header.Set("Idempotency-Key", event.EventID)
	client := *d.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return errors.New("notification delivery unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || response.TLS == nil || len(response.TLS.VerifiedChains) == 0 || len(response.TLS.PeerCertificates) == 0 {
		return errors.New("notification acknowledgement not trusted")
	}
	identities := response.TLS.PeerCertificates[0].URIs
	if len(identities) != 1 || identities[0].String() != peer.Principal {
		return errors.New("notification recipient identity mismatch")
	}
	var result struct {
		Data struct {
			GatewayID    string `json:"gatewayId"`
			Instance     string `json:"instance"`
			RevocationID string `json:"revocationId"`
			LeaseID      string `json:"leaseId"`
			Stopped      bool   `json:"stoppedNewRequests"`
			Terminated   bool   `json:"activeStreamsTerminated"`
			Accepted     bool   `json:"accepted"`
		} `json:"data"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 65537))
	if decoder.Decode(&result) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid notification acknowledgement")
	}
	if revocation {
		var original struct {
			LeaseID      string `json:"leaseId"`
			RevocationID string `json:"revocationId"`
		}
		_ = json.Unmarshal([]byte(event.Payload), &original)
		if result.Data.GatewayID != peer.ID || result.Data.LeaseID != original.LeaseID || result.Data.RevocationID != original.RevocationID || !result.Data.Stopped || !result.Data.Terminated {
			return errors.New("incomplete revocation acknowledgement")
		}
	} else if result.Data.Instance != peer.ID || !result.Data.Accepted {
		return errors.New("incomplete notification acknowledgement")
	}
	return nil
}
