package gatewayresolver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	reader "github.com/k8s-ai/k8s-ai/internal/kubernetes"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"io"
	"k8s.io/client-go/kubernetes"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

func (a HTTPAuthority) reveal(ctx context.Context, id string, recheck bool) (*model.SecretRevealTicket, error) {
	if !workloadidentity.Identifier(id) || a.Client == nil {
		return nil, ErrDenied
	}
	endpoint := strings.TrimRight(a.Endpoint, "/") + "/internal/v1/gateway/reveals/" + id
	raw, _ := json.Marshal(map[string]bool{"recheck": recheck})
	req, e := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(raw))
	if e != nil {
		return nil, e
	}
	requestID := rand.Text()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", requestID)
	req.Header.Set("Idempotency-Key", requestID)
	client := *a.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, e := client.Do(req)
	if e != nil {
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	principal, ok := pinnedPrincipal(a.Principal)
	if !ok || response.StatusCode != 200 || response.TLS == nil || len(response.TLS.VerifiedChains) == 0 || len(response.TLS.PeerCertificates) == 0 || len(response.TLS.PeerCertificates[0].URIs) != 1 || !principalMatches(principal, response.TLS.PeerCertificates[0].URIs[0].String()) {
		return nil, ErrDenied
	}
	var envelope struct {
		RequestID string                    `json:"requestId"`
		Data      *model.SecretRevealTicket `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 16385)).Decode(&envelope) != nil || envelope.RequestID != requestID || envelope.Data == nil || envelope.Data.ID != id || !envelope.Data.ExpiresAt.After(time.Now()) {
		return nil, ErrDenied
	}
	return envelope.Data, nil
}
func (r Resolver) serveSecretReveal(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	identity := r.Identity
	identity.Audience = "api"
	caller, e := identity.Authenticate(req.Context(), req.TLS)
	if e != nil || caller.Role != "api" || req.Method != "POST" || req.URL.RawQuery != "" {
		http.Error(w, "reveal denied", 403)
		return
	}
	var input struct {
		TicketID string `json:"ticketId"`
	}
	if json.NewDecoder(io.LimitReader(req.Body, 4097)).Decode(&input) != nil {
		http.Error(w, "reveal denied", 400)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()
	ticket, e := r.Authority.reveal(ctx, input.TicketID, false)
	if e != nil {
		http.Error(w, "reveal denied", 403)
		return
	}
	raw, version, e := r.Credentials.ExecutionConfig(ctx, ticket.ClusterID)
	if e != nil || version != ticket.CredentialVersion {
		http.Error(w, "reveal unavailable", 503)
		return
	}
	defer clear(raw)
	config, e := readTargetConfig(raw)
	if e != nil {
		http.Error(w, "reveal unavailable", 503)
		return
	}
	var count atomic.Int32
	check := func() error {
		if _, e := identity.Authenticate(ctx, req.TLS); e != nil {
			return e
		}
		current, e := r.Credentials.ExecutionVersion(ctx, ticket.ClusterID)
		if e != nil || current != version {
			return ErrDenied
		}
		_, e = r.Authority.reveal(ctx, input.TicketID, true)
		return e
	}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return revealSourceTransport{next: next, check: check, path: "/api/v1/namespaces/" + ticket.Namespace + "/secrets/" + ticket.Name, count: &count}
	})
	cs, e := kubernetes.NewForConfig(config)
	if e != nil {
		http.Error(w, "reveal unavailable", 503)
		return
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if check() != nil {
					cancel()
					return
				}
			}
		}
	}()
	values, e := reader.NewClientWithClientset(cs).GetSecretValues(ctx, ticket.Namespace, ticket.Name, ticket.Keys)
	defer func() {
		for _, v := range values {
			clear(v)
		}
	}()
	if e != nil || check() != nil {
		http.Error(w, "reveal denied or unavailable", 403)
		return
	}
	total := 0
	for _, value := range values {
		total += len(value)
		if len(value) > 16<<10 || total > 32<<10 {
			http.Error(w, "reveal size exceeded", 413)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"values": values})
}

type revealSourceTransport struct {
	next  http.RoundTripper
	check func() error
	path  string
	count *atomic.Int32
}

func (t revealSourceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" || r.URL.Path != t.path || r.URL.RawQuery != "" || t.count.Add(1) != 1 {
		return nil, errors.New("reveal request exceeds bound target")
	}
	if e := t.check(); e != nil {
		return nil, e
	}
	response, e := t.next.RoundTrip(r)
	if e == nil {
		response.Body = &secretBoundedBody{ReadCloser: response.Body, left: 1 << 20}
	}
	return response, e
}
