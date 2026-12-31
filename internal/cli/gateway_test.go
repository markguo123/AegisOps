package cli

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/config"
)

func gatewayCfg(t *testing.T) *config.Config {
	t.Helper()
	cfg := defaultCfg(t)
	cfg.Platform.Gateway = config.PlatformGatewayConfig{
		Enabled:     true,
		Addr:        ":9444",
		StateDir:    t.TempDir(),
		TrustDomain: "aegisops.internal",
		Instance:    "gateway-0",
		Names:       []string{"gateway.aegisops.internal"},
		InternalAPI: "https://api.aegisops.internal:8443",
		WorkloadID:  "gateway-0",
	}
	return cfg
}

func runGateway(t *testing.T, cfg *config.Config) error {
	t.Helper()
	root := NewRootCmd(testDeps(cfg, &fakeScan{}))
	root.SetArgs([]string{"gateway"})
	return root.Execute()
}

func TestGatewayCommandRequiresEnabledSection(t *testing.T) {
	cfg := defaultCfg(t)
	cfg.Platform.Gateway.Enabled = false
	err := runGateway(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "platform.gateway.enabled is false") {
		t.Fatalf("expected disabled-section rejection, got %v", err)
	}
}

func TestGatewayCommandRequiresServiceIdentity(t *testing.T) {
	cfg := gatewayCfg(t)
	t.Setenv("AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN", "")
	err := runGateway(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN") {
		t.Fatalf("expected bootstrap-token requirement, got %v", err)
	}
}

func TestGatewayCommandRequiresEncryptionKey(t *testing.T) {
	cfg := gatewayCfg(t)
	t.Setenv("AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN", "bootstrap")
	t.Setenv("AEGISOPS_ENC_KEY", "")
	err := runGateway(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "AEGISOPS_ENC_KEY") {
		t.Fatalf("expected encryption-key requirement, got %v", err)
	}
}

func TestGatewayConfigValidationRejectsMismatchedTrustDomain(t *testing.T) {
	cfg := gatewayCfg(t)
	cfg.Platform.Internal.TrustDomain = "other.internal"
	err := validateGatewayConfig(cfg.Platform.Gateway, cfg.Platform.Internal)
	if err == nil || !strings.Contains(err.Error(), "trust_domain") {
		t.Fatalf("expected trust-domain mismatch, got %v", err)
	}
}

func TestGatewayConfigValidationRejectsUnlistedListenerName(t *testing.T) {
	cfg := gatewayCfg(t)
	cfg.Platform.Internal.TrustDomain = "aegisops.internal"
	cfg.Platform.Internal.Names = []string{"api.aegisops.internal"}
	err := validateGatewayConfig(cfg.Platform.Gateway, cfg.Platform.Internal)
	if err == nil || !strings.Contains(err.Error(), "platform.internal.names") {
		t.Fatalf("expected listener-name rejection, got %v", err)
	}
}

func TestGatewayConfigValidationAcceptsMatchingConfig(t *testing.T) {
	cfg := gatewayCfg(t)
	cfg.Platform.Internal.TrustDomain = "aegisops.internal"
	cfg.Platform.Internal.Names = []string{"api.aegisops.internal", "gateway.aegisops.internal"}
	if err := validateGatewayConfig(cfg.Platform.Gateway, cfg.Platform.Internal); err != nil {
		t.Fatalf("valid gateway config rejected: %v", err)
	}
}

func TestGatewayNativeTLSKeepsVerifiedChains(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := verifiedWorkloadTransport(roots, tls.Certificate{}, "")
	defer transport.CloseIdleConnections()
	req, _ := http.NewRequest("GET", server.URL, nil)
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.TLS == nil || len(response.TLS.VerifiedChains) == 0 {
		t.Fatal("Gateway authority cannot verify native TLS chain")
	}
	untrusted := verifiedWorkloadTransport(x509.NewCertPool(), tls.Certificate{}, "")
	defer untrusted.CloseIdleConnections()
	if r, err := untrusted.RoundTrip(req); err == nil {
		r.Body.Close()
		t.Fatal("untrusted API accepted")
	}
	wrongName := verifiedWorkloadTransport(roots, tls.Certificate{}, "wrong.invalid")
	defer wrongName.CloseIdleConnections()
	if r, err := wrongName.RoundTrip(req); err == nil {
		r.Body.Close()
		t.Fatal("wrong API hostname accepted")
	}
}
