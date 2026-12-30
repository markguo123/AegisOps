package controlplane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"io"
	"net/http"
	"strings"
	"time"
)

// RevealSecret is a dedicated, non-persistent plaintext response to an explicit user click.
func (p *Plane) RevealSecret(ctx context.Context, sessionID, actor, sessionHash, namespace, name string, keys []string) (map[string][]byte, error) {
	source, ok := p.revealStore.(store.SecretRevealStore)
	if !ok || len(p.revealPeers) == 0 || p.revealClient == nil {
		return nil, errors.New("reveal Gateway unavailable")
	}
	sess, e := p.revealStore.Sessions().Get(ctx, sessionID)
	if e != nil || sess.UserID != actor {
		return nil, errors.New("reveal session denied")
	}
	version, e := p.revealVersions.ExecutionVersion(ctx, sess.Cluster)
	if e != nil {
		return nil, e
	}
	ticket := model.SecretRevealTicket{ID: "reveal-" + rand.Text(), SessionID: sessionID, ActorID: actor, SessionHash: sessionHash, ClusterID: sess.Cluster, Namespace: namespace, Name: name, Keys: keys, CredentialVersion: version, ExpiresAt: time.Now().Add(20 * time.Second)}
	if e = source.CreateSecretReveal(ctx, ticket); e != nil {
		return nil, e
	}
	peer := p.revealPeers[0]
	raw, _ := json.Marshal(map[string]string{"ticketId": ticket.ID})
	request, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(peer.Endpoint, "/")+"/gateway/v1/secret-reveal", bytes.NewReader(raw))
	if e != nil {
		return nil, e
	}
	request.Header.Set("Content-Type", "application/json")
	client := *p.revealClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, e := client.Do(request)
	if e != nil {
		return nil, errors.New("reveal response unavailable; no retry")
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || response.TLS == nil || len(response.TLS.VerifiedChains) == 0 || len(response.TLS.PeerCertificates) == 0 || len(response.TLS.PeerCertificates[0].URIs) != 1 || response.TLS.PeerCertificates[0].URIs[0].String() != peer.Principal {
		return nil, errors.New("reveal response denied or untrusted")
	}
	var result struct {
		Values map[string][]byte `json:"values"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 65537)).Decode(&result) != nil || len(result.Values) != len(keys) {
		return nil, errors.New("reveal response invalid")
	}
	for _, key := range keys {
		if _, ok := result.Values[key]; !ok {
			return nil, errors.New("reveal keys differ")
		}
	}
	return result.Values, nil
}
