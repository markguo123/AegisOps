package controlapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

const claimBody = `{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"get_deployment","toolVersion":"1"}],"waitSeconds":0}`

type fixture struct {
	h           *Handler
	ledger      store.ExecutionClaimAPIStore
	store       store.CanonicalExecutionStore
	ca, leaf    *x509.Certificate
	caKey       *ecdsa.PrivateKey
	clientKey   *ecdsa.PrivateKey
	active      atomic.Bool
	unavailable atomic.Bool
	empty       chan struct{}
	queries     atomic.Int32
}

type trackingLedger struct {
	store.ExecutionClaimAPIStore
	empty   chan struct{}
	queries *atomic.Int32
}

func (s trackingLedger) ClaimExecutionRequest(ctx context.Context, key store.ExecutionRequestKey, kind, worker string, lease time.Duration, caps []store.ExecutionCapability, finish bool) (*store.ExecutionAPIReceipt, error) {
	s.queries.Add(1)
	receipt, err := s.ExecutionClaimAPIStore.ClaimExecutionRequest(ctx, key, kind, worker, lease, caps, finish)
	if receipt == nil && err == nil {
		select {
		case s.empty <- struct{}{}:
		default:
		}
	}
	return receipt, err
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return newFixtureWithStore(t, s)
}

func newFixtureWithStore(t *testing.T, s store.Store) *fixture {
	t.Helper()
	f := &fixture{empty: make(chan struct{}, 8)}
	f.active.Store(true)
	f.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &f.caKey.PublicKey, f.caKey)
	if err != nil {
		t.Fatal(err)
	}
	f.ca, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	f.leaf, f.clientKey = f.issue(t, "spiffe://test.internal/api/tool-executor/worker", time.Now().Add(time.Hour))
	pool := x509.NewCertPool()
	pool.AddCert(f.ca)
	f.ledger = s.(store.ExecutionClaimAPIStore)
	f.store = s.(store.CanonicalExecutionStore)
	f.h, err = New(trackingLedger{f.ledger, f.empty, &f.queries}, Config{ClientCAs: pool, TrustDomain: "test.internal", CertificateActive: func(context.Context, string) (bool, error) {
		if f.unavailable.Load() {
			return false, errors.New("private backend diagnostics must not leak")
		}
		return f.active.Load(), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) issue(t *testing.T, identity string, expiry time.Time) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(identity)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: serial, NotBefore: time.Now().Add(-time.Hour), NotAfter: expiry,
		URIs: []*url.URL{u}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, f.ca, &key.PublicKey, f.caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf, key
}

func (f *fixture) request(body, key, path string) *http.Request {
	r := httptest.NewRequest("POST", "https://internal"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Request-ID", "test-request")
	r.Header.Set("Idempotency-Key", key)
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, PeerCertificates: []*x509.Certificate{f.leaf, f.ca}, VerifiedChains: [][]*x509.Certificate{{f.leaf, f.ca}}}
	return r
}

func (f *fixture) create(t *testing.T, id string) {
	t.Helper()
	err := f.store.CreateCanonicalExecution(context.Background(), store.ExecutionSpec{ExecutionID: id, SessionID: "session", ToolCallID: id, RunID: "personal-run",
		ActorID: "actor", ExecutorType: "cluster_tool", ToolName: "get_deployment", ToolVersion: "1", SpecDigest: "digest", CredentialVersion: "version",
		Arguments: "{}", Target: `{"clusterId":"cluster"}`, IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}, "approved")
	if err != nil {
		t.Fatal(err)
	}
}

func perform(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestClaimsMTLSAndReplay(t *testing.T) {
	f := newFixture(t)
	f.create(t, "execution")
	srv := httptest.NewUnstartedServer(f.h)
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: f.h.ca}
	srv.StartTLS()
	defer srv.Close()
	client := srv.Client()
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{f.leaf.Raw, f.ca.Raw}, PrivateKey: f.clientKey}}
	send := func() []byte {
		t.Helper()
		r, _ := http.NewRequest("POST", srv.URL+"/internal/v1/executions/claims", strings.NewReader(claimBody))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Request-ID", "network-request")
		r.Header.Set("Idempotency-Key", "network-key")
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body bytes.Buffer
		_, _ = body.ReadFrom(res.Body)
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", res.StatusCode, body.String())
		}
		return body.Bytes()
	}
	first, second := send(), send()
	if !bytes.Equal(first, second) {
		t.Fatalf("response changed: %s / %s", first, second)
	}
	var result struct {
		Data struct {
			ExecutionSpec struct {
				ExecutionID string         `json:"executionId"`
				Arguments   map[string]any `json:"arguments"`
				TaskID      string         `json:"taskId"`
			} `json:"executionSpec"`
			ClaimGeneration int64 `json:"claimGeneration"`
		} `json:"data"`
	}
	if err := json.Unmarshal(first, &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.ExecutionSpec.ExecutionID != "execution" || result.Data.ExecutionSpec.Arguments == nil || result.Data.ExecutionSpec.TaskID != "" || result.Data.ClaimGeneration != 1 {
		t.Fatalf("%s", first)
	}
	// Renewal derives the holder from the certificate, never a request workerId.
	w := perform(f.h, f.request(`{"claimGeneration":1}`, "renew", "/internal/v1/executions/execution/lease"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cancelRequested":false`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestClaimsIdentityBoundaries(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name, uri, body            string
		noTLS, noVerified, expired bool
		status                     int
	}{
		{name: "anonymous", noTLS: true, status: 401},
		{name: "unverified", noVerified: true, status: 401},
		{name: "wrong audience", uri: "spiffe://test.internal/gateway/tool-executor/worker", status: 403},
		{name: "wrong trust domain", uri: "spiffe://other.internal/api/tool-executor/worker", status: 401},
		{name: "expired on live connection", expired: true, status: 401},
		{name: "runtime role", uri: "spiffe://test.internal/api/runtime/worker", status: 403},
		{name: "runner claims cluster", uri: "spiffe://test.internal/api/runner/worker", status: 403},
		{name: "worker substitution", body: strings.Replace(claimBody, `"worker"`, `"another"`, 1), status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = claimBody
			}
			r := f.request(body, "identity-"+strings.ReplaceAll(tc.name, " ", "-"), "/internal/v1/executions/claims")
			if tc.uri != "" || tc.expired {
				u := tc.uri
				if u == "" {
					u = "spiffe://test.internal/api/tool-executor/worker"
				}
				expiry := time.Now().Add(time.Hour)
				if tc.expired {
					expiry = time.Now().Add(-time.Minute)
				}
				leaf, _ := f.issue(t, u, expiry)
				r.TLS.PeerCertificates = []*x509.Certificate{leaf, f.ca}
			}
			if tc.noTLS {
				r.TLS = nil
			} else if tc.noVerified {
				r.TLS.VerifiedChains = nil
			}
			r.Header.Set("X-Worker-ID", "worker")
			r.Header.Set("X-Service-Role", "tool-executor")
			w := perform(f.h, r)
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
	f.active.Store(false)
	w := perform(f.h, f.request(claimBody, "revoked", "/internal/v1/executions/claims"))
	if w.Code != 401 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.unavailable.Store(true)
	w = perform(f.h, f.request(claimBody, "unavailable", "/internal/v1/executions/claims"))
	if w.Code != 503 || strings.Contains(w.Body.String(), "private backend") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestClaimsValidationAndEmptyReplay(t *testing.T) {
	f := newFixture(t)
	for _, body := range []string{
		`{}`, `null`, claimBody + `{}`, strings.Replace(claimBody, `"waitSeconds":0`, `"waitSeconds":21`, 1),
		strings.Replace(claimBody, `"waitSeconds":0`, `"leaseSeconds":9`, 1),
		strings.Replace(claimBody, `"waitSeconds":0`, `"unknown":true`, 1),
	} {
		w := perform(f.h, f.request(body, "invalid", "/internal/v1/executions/claims"))
		if w.Code != 400 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	w := perform(f.h, f.request(strings.Repeat(" ", 33<<10)+claimBody, "large", "/internal/v1/executions/claims"))
	if w.Code != 413 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = perform(f.h, f.request(claimBody, "empty", "/internal/v1/executions/claims"))
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.create(t, "later")
	w = perform(f.h, f.request(claimBody, "empty", "/internal/v1/executions/claims"))
	if w.Code != 204 {
		t.Fatalf("replayed empty poll claimed work: %d %s", w.Code, w.Body)
	}
	w = perform(f.h, f.request(strings.Replace(claimBody, `"waitSeconds":0`, `"waitSeconds":1`, 1), "empty", "/internal/v1/executions/claims"))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "IDEMPOTENCY_CONFLICT") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestClaimsCaseSensitiveIdentityAndKeys(t *testing.T) {
	f := newFixture(t)
	f.create(t, "one")
	f.create(t, "two")
	first := perform(f.h, f.request(claimBody, "Same-Key", "/internal/v1/executions/claims"))
	second := perform(f.h, f.request(claimBody, "same-key", "/internal/v1/executions/claims"))
	if first.Code != 200 || second.Code != 200 || first.Body.String() == second.Body.String() {
		t.Fatalf("case-sensitive keys merged: %d %s / %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	// A different signed instance with only a case change must neither replay
	// the first instance's receipt nor renew its lease.
	f.leaf, _ = f.issue(t, "spiffe://test.internal/api/tool-executor/Worker", time.Now().Add(time.Hour))
	otherBody := strings.Replace(claimBody, `"worker"`, `"Worker"`, 1)
	other := perform(f.h, f.request(otherBody, "Same-Key", "/internal/v1/executions/claims"))
	if other.Code != 204 {
		t.Fatalf("identity domains merged: %d %s", other.Code, other.Body)
	}
	var result struct {
		Data struct {
			ExecutionSpec struct {
				ID string `json:"executionId"`
			} `json:"executionSpec"`
		} `json:"data"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	other = perform(f.h, f.request(`{"claimGeneration":1}`, "wrong-holder", "/internal/v1/executions/"+result.Data.ExecutionSpec.ID+"/lease"))
	if other.Code != 409 {
		t.Fatalf("other instance renewed lease: %d %s", other.Code, other.Body)
	}
}

func TestClaimsLongPoll(t *testing.T) {
	for _, mode := range []string{"notify", "fallback", "revoke", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			seconds := "2"
			if mode == "timeout" {
				seconds = "1"
			}
			r := f.request(strings.Replace(claimBody, `"waitSeconds":0`, `"waitSeconds":`+seconds, 1), "poll", "/internal/v1/executions/claims")
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			r = r.WithContext(ctx)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- perform(f.h, r) }()
			select {
			case <-f.empty:
			case <-time.After(3 * time.Second):
				t.Fatal("poll did not query")
			}
			switch mode {
			case "notify":
				f.create(t, "wake")
				f.h.Notify("cluster_tool")
			case "fallback":
				f.create(t, "wake")
			case "revoke":
				f.active.Store(false)
				f.h.Notify("cluster_tool")
			case "cancel":
				cancel()
			}
			select {
			case w := <-done:
				if mode == "fallback" && f.queries.Load() != 2 {
					t.Fatalf("waiting repeatedly queried the execution ledger: %d", f.queries.Load())
				}
				expected := 200
				if mode == "revoke" {
					expected = 401
				}
				if mode == "timeout" {
					expected = 204
				}
				if w.Code != expected {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				if mode == "cancel" {
					if w.Body.Len() != 0 {
						t.Fatal("canceled poll wrote a response")
					}
					f.create(t, "after-cancel")
					w = perform(f.h, f.request(claimBody, "poll", "/internal/v1/executions/claims"))
					if w.Code != 200 {
						t.Fatalf("canceled poll left pending receipt: %d %s", w.Code, w.Body)
					}
				}
			case <-time.After(4 * time.Second):
				t.Fatal("long poll did not finish")
			}
		})
	}
}
