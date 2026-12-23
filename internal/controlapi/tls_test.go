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
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestKubernetesDynamicWorkloadTLS(t *testing.T) {
	f := newFixture(t)
	directory := t.TempDir()
	caPath := filepath.Join(directory, "ca.pem")
	certPath := filepath.Join(directory, "server.pem")
	keyPath := filepath.Join(directory, "server-key.pem")
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ca.Raw}))
	generate := func(serial int64) ([]byte, []byte) {
		t.Helper()
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		template := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, err := x509.CreateCertificate(rand.Reader, template, f.ca, &key.PublicKey, f.caKey)
		if err != nil {
			t.Fatal(err)
		}
		pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	}
	cert, key := generate(10)
	write(certPath, cert)
	write(keyPath, key)
	material, err := NewWorkloadTLS(caPath, certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { material.Run(ctx); close(done) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("certificate controllers did not stop")
		}
	}()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	server.TLS = material.ServerConfig()
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(f.ca)
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{{Certificate: [][]byte{f.leaf.Raw}, PrivateKey: f.clientKey}}}, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	check := func(serial int64) {
		t.Helper()
		response, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 204 || response.TLS.PeerCertificates[0].SerialNumber.Int64() != serial {
			t.Fatalf("unexpected TLS response or certificate: %d", response.StatusCode)
		}
	}
	check(10)
	// The bootstrap listener must be usable before a workload owns a client
	// certificate, without making ordinary control routes anonymous.
	db := f.store.(store.Store)
	cipher, err := cluster.NewCipher(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	provider := &AuthorityProvider{Settings: db.Settings(), Registry: db.(store.WorkloadIdentityStore), Cipher: cipher, TrustDomain: "test.internal"}
	if err := provider.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.h.authority = provider
	issuer, err := provider.Issuer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enrollment, bootstrap, err := issuer.CreateEnrollment(ctx, "api", "runtime", "runtime1")
	if err != nil {
		t.Fatal(err)
	}
	csrKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, csrKey)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"bootstrapToken": bootstrap, "csr": csr})
	if err != nil {
		t.Fatal(err)
	}
	bootstrapServer := httptest.NewUnstartedServer(f.h)
	bootstrapServer.TLS = material.EnrollmentServerConfig()
	bootstrapServer.StartTLS()
	defer bootstrapServer.Close()
	bootstrapTransport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	defer bootstrapTransport.CloseIdleConnections()
	bootstrapClient := &http.Client{Transport: bootstrapTransport, Timeout: 3 * time.Second}
	var issued string
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest("POST", bootstrapServer.URL+"/internal/v1/workloads/"+enrollment.ID+"/certificates", bytes.NewReader(body))
		req.Header.Set("X-Request-ID", "bootstrap")
		req.Header.Set("Idempotency-Key", "bootstrap")
		req.Header.Set("Content-Type", "application/json")
		response, err := bootstrapClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var receipt struct {
			Data struct {
				Certificate string `json:"certificatePem"`
			} `json:"data"`
		}
		err = json.NewDecoder(response.Body).Decode(&receipt)
		response.Body.Close()
		if err != nil || response.StatusCode != 201 || receipt.Data.Certificate == "" {
			t.Fatalf("bootstrap response status=%d decode=%v", response.StatusCode, err)
		}
		if i == 0 {
			issued = receipt.Data.Certificate
		} else if issued != receipt.Data.Certificate {
			t.Fatal("bootstrap lost-response retry issued another certificate")
		}
	}
	response, err := bootstrapClient.Get(bootstrapServer.URL + "/internal/v1/executions/claims")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatalf("anonymous ordinary API accepted: %d", response.StatusCode)
	}
	nextCert, nextKey := generate(11)
	write(certPath, nextCert)
	if err := material.certificate.RunOnce(ctx); err == nil {
		t.Fatal("accepted a mismatched certificate/key update")
	}
	// A partial file update leaves the last valid pair available.
	if err := material.controller.RunOnce(); err != nil {
		t.Fatal(err)
	}
	check(10)
	write(keyPath, nextKey)
	if err := material.certificate.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := material.controller.RunOnce(); err != nil {
		t.Fatal(err)
	}
	check(11)
}
