package gatewayplane

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test internal CA"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue signs the CSR public key with the requested key usage. The URI is the
// caller's workload principal: for the client certificate it must be an API
// identity so the revocation route accepts it.
func (c *testCA) issue(t *testing.T, csr *x509.CertificateRequest, server bool) []byte {
	t.Helper()
	ext := []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	if server {
		ext = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	uri, _ := url.Parse("spiffe://aegisops.internal/api/api/api1")
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), DNSNames: csr.DNSNames, URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: ext}
	der, err := x509.CreateCertificate(rand.Reader, template, c.cert, csr.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// enrollmentAPI is the smallest faithful enrollment counterpart: it parses the
// CSR, signs it for the requested purpose and returns the certificate JSON.
func enrollmentAPI(t *testing.T, ca *testCA) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			CSR   []byte   `json:"csr"`
			Names []string `json:"names"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			w.WriteHeader(400)
			return
		}
		csr, err := x509.ParseCertificateRequest(input.CSR)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		certificate := ca.issue(t, csr, strings.HasSuffix(r.URL.Path, "/serving-certificates"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"certificatePem": string(certificate)}})
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{ca.listener(t)}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// listener returns a server certificate for the local enrollment endpoint that
// chains to the same test CA the Gateway is configured to trust.
func (c *testCA) listener(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, c.cert, &key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// identityStore implements only the certificate liveness check the Gateway
// needs; every enrollment is treated as active.
type identityStore struct {
	store.Store
	mu     sync.Mutex
	active map[string]bool
}

func (s *identityStore) GetWorkloadCertificate(context.Context, string) (*store.WorkloadCertificate, error) {
	return nil, store.ErrNotFound
}
func (s *identityStore) ReadExecutionRequest(context.Context, store.ExecutionRequestKey) (*store.ControlAPIReceipt, error) {
	return nil, nil
}
func (s *identityStore) RegisterWorkloadCertificateRequest(context.Context, store.ExecutionRequestKey, store.WorkloadCertificate, string, string, string) (*store.ControlAPIReceipt, error) {
	return nil, nil
}
func (s *identityStore) CreateWorkloadEnrollment(context.Context, store.WorkloadEnrollment) error {
	return nil
}
func (s *identityStore) GetWorkloadEnrollment(context.Context, string) (*store.WorkloadEnrollment, error) {
	return nil, store.ErrNotFound
}
func (s *identityStore) RegisterWorkloadCertificate(context.Context, store.WorkloadCertificate, string, string) error {
	return nil
}
func (s *identityStore) WorkloadCertificateActive(_ context.Context, fingerprint string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[fingerprint], nil
}
func (s *identityStore) RevokeWorkloadEnrollment(context.Context, string) error { return nil }

func newPlane(t *testing.T) (*Plane, *testCA, string) {
	t.Helper()
	ca := newTestCA(t)
	enrollment := enrollmentAPI(t, ca)
	dir := t.TempDir()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.pem) {
		t.Fatal("test CA not loaded")
	}
	enroller := &workloadidentity.Enroller{BaseURL: enrollment.URL, WorkloadID: "gateway", BootstrapToken: "bootstrap-token", Dir: dir, Names: []string{"gateway.test"}, Roots: roots}
	identities := &identityStore{active: map[string]bool{}}
	plane, err := New(context.Background(), Options{Config: config.PlatformGatewayConfig{Addr: "127.0.0.1:0", StateDir: dir, TrustDomain: "aegisops.internal", Instance: "gateway1", Names: []string{"gateway.test"}}, Enroller: enroller, Trust: func(context.Context) ([]byte, error) { return ca.pem, nil }, Store: identities})
	if err != nil {
		t.Fatal(err)
	}
	// Mark the enrolled client identity active so revocation calls authenticate.
	encoded, err := os.ReadFile(filepath.Join(dir, workloadidentity.ClientCertFile))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(encoded)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := k8sgatewayFingerprint(leaf.Raw)
	identities.active[fingerprint] = true
	return plane, ca, dir
}

func k8sgatewayFingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func clientFor(t *testing.T, ca *testCA, dir, addr, name string) *http.Client {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.pem) {
		t.Fatal("test CA not loaded")
	}
	certificate, err := tls.LoadX509KeyPair(filepath.Join(dir, workloadidentity.ClientCertFile), filepath.Join(dir, workloadidentity.ClientKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: name, Certificates: []tls.Certificate{certificate}}, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}, Timeout: 5 * time.Second}
}

func TestPlaneEnrollsServesRevocationAndFailsClosed(t *testing.T) {
	plane, ca, dir := newPlane(t)
	ctx, cancel := context.WithCancel(context.Background())
	addr, err := plane.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = plane.Shutdown(shutdownCtx)
	})
	for _, name := range []string{workloadidentity.ClientCertFile, workloadidentity.ServingCertFile, caBundleFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	client := clientFor(t, ca, dir, addr.String(), "gateway.test")
	response, err := client.Get("https://gateway.test/readyz")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("readyz=%d", response.StatusCode)
	}
	// The exec route is mounted but no exec lease authority is configured, so it
	// must fail closed instead of proxying an unauthorized upgrade.
	request, err := http.NewRequest(http.MethodGet, "https://gateway.test/gateway/v1/clusters/c/api/v1/namespaces/n/pods/p/exec", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Upgrade", "websocket")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 503 {
		t.Fatalf("exec without authority=%d", response.StatusCode)
	}
	body, err := json.Marshal(map[string]string{"revocationId": "revocation", "executionId": "execution", "reason": "operator"})
	if err != nil {
		t.Fatal(err)
	}
	request, err = http.NewRequest(http.MethodPost, "https://gateway.test/internal/v1/access-leases/lease1/revoke", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", "request")
	request.Header.Set("Idempotency-Key", "idempotency")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("revocation=%d %s", response.StatusCode, raw)
	}
	var receipt struct {
		Data struct {
			GatewayID string `json:"gatewayId"`
			LeaseID   string `json:"leaseId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Data.GatewayID != "gateway1" || receipt.Data.LeaseID != "lease1" {
		t.Fatalf("revocation receipt=%s", raw)
	}
	// A caller without a component certificate cannot cut streams.
	anonymous := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: func() *x509.CertPool {
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(ca.pem)
		return roots
	}(), ServerName: "gateway.test"}, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr.String())
	}}, Timeout: 5 * time.Second}
	if _, err := anonymous.Get("https://gateway.test/readyz"); err == nil {
		t.Fatal("anonymous caller completed the mTLS handshake")
	}
}
