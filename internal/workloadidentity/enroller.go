package workloadidentity

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	ClientCertFile  = "client.crt"
	ClientKeyFile   = "client.key"
	ServingCertFile = "server.crt"
	ServingKeyFile  = "server.key"
	// refreshInterval bounds how long a rotated trust anchor or a certificate
	// past its half-life can go unnoticed. Renewal itself is a cheap POST.
	refreshInterval = time.Minute
)

// Enroller obtains and renews this process's workload certificates from the
// internal control API. It is the client side of the enrollment contract:
// a one-time bootstrap token proves the right to a workload identity, and the
// resulting client certificate proves the right to a listener certificate.
//
// Only the API holds the CA signer. This type never sees it, cannot create
// enrollments and cannot request a listener name the operator did not list.
type Enroller struct {
	BaseURL        string
	WorkloadID     string
	BootstrapToken string
	Dir            string
	// Names is the requested listener DNS name set. Empty means this component
	// does not serve mTLS and only needs a client identity.
	Names []string
	// Roots verifies the API listener. Refresh it from the trust bundle when the
	// CA rotates; a nil pool fails closed rather than skipping verification.
	Roots  *x509.CertPool
	Client *http.Client

	mu sync.Mutex
}

// ClientCertificate returns a currently valid client identity, enrolling with
// the bootstrap token or renewing before half-life as needed.
func (e *Enroller) ClientCertificate(ctx context.Context) (tls.Certificate, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	certPath, keyPath := filepath.Join(e.Dir, ClientCertFile), filepath.Join(e.Dir, ClientKeyFile)
	if err := e.ensure(ctx, certPath, keyPath); err != nil {
		return tls.Certificate{}, err
	}
	return loadPair(certPath, keyPath)
}

// ServingCertificate returns a currently valid listener certificate. It always
// requires the client identity first, because listener names are authorized
// against the calling workload rather than against a bootstrap token.
func (e *Enroller) ServingCertificate(ctx context.Context) (tls.Certificate, error) {
	if len(e.Names) == 0 {
		return tls.Certificate{}, errors.New("no listener names configured")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ensure(ctx, filepath.Join(e.Dir, ClientCertFile), filepath.Join(e.Dir, ClientKeyFile)); err != nil {
		return tls.Certificate{}, err
	}
	certPath, keyPath := filepath.Join(e.Dir, ServingCertFile), filepath.Join(e.Dir, ServingKeyFile)
	if err := e.ensure(ctx, certPath, keyPath); err != nil {
		return tls.Certificate{}, err
	}
	return loadPair(certPath, keyPath)
}

// Maintain renews both certificates and re-reads the trust bundle until the
// context ends. A failed pass is retried: the previously written material keeps
// serving, and a transient API outage must not drop a working listener.
func (e *Enroller) Maintain(ctx context.Context, roots func(context.Context) (*x509.CertPool, error)) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if roots != nil {
				if pool, err := roots(ctx); err == nil && pool != nil {
					e.mu.Lock()
					e.Roots = pool
					e.mu.Unlock()
				}
			}
			if _, err := e.ClientCertificate(ctx); err != nil {
				continue
			}
			if len(e.Names) > 0 {
				_, _ = e.ServingCertificate(ctx)
			}
		}
	}
}

// ensure rewrites one key pair when it is missing, unreadable, about to expire
// or no longer chains to a trusted anchor.
func (e *Enroller) ensure(ctx context.Context, certPath, keyPath string) error {
	key, err := loadOrCreateKey(keyPath)
	if err != nil {
		return err
	}
	if current(certPath, key) {
		return nil
	}
	if err := os.MkdirAll(e.Dir, 0o700); err != nil {
		return fmt.Errorf("prepare workload state directory: %w", err)
	}
	certificate, err := e.request(ctx, certPath, key)
	if err != nil {
		return err
	}
	der, err := parseCertificate(certificate)
	if err != nil {
		return err
	}
	if err := e.verify(der); err != nil {
		return err
	}
	encodedKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writeInPlace(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encodedKey}), 0o600); err != nil {
		return err
	}
	// Key before certificate: a crash in between leaves a pair that the next
	// start rewrites, never a certificate whose key is missing.
	return writeInPlace(certPath, certificate, 0o644)
}

// request performs the enrollment, renewal or listener-certificate call that
// matches the file being written.
func (e *Enroller) request(ctx context.Context, certPath string, key *ecdsa.PrivateKey) ([]byte, error) {
	client, err := e.httpClient(certPath)
	if err != nil {
		return nil, err
	}
	names := []string(nil)
	if filepath.Base(certPath) == ServingCertFile {
		names = e.Names
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: e.WorkloadID}, DNSNames: names}, key)
	if err != nil {
		return nil, err
	}
	path := "/internal/v1/workloads/" + e.WorkloadID + "/certificates"
	payload := map[string]any{"csr": csr}
	switch {
	case filepath.Base(certPath) == ServingCertFile:
		path = "/internal/v1/workloads/" + e.WorkloadID + "/serving-certificates"
		payload["names"] = names
	case present(filepath.Join(e.Dir, ClientCertFile)):
		path += "/renew"
	default:
		payload["bootstrapToken"] = e.BootstrapToken
	}
	return e.post(ctx, client, path, payload)
}

// httpClient selects the authentication mode: an installed client certificate
// proves identity, otherwise the bootstrap token does.
func (e *Enroller) httpClient(certPath string) (*http.Client, error) {
	if e.Client != nil {
		return e.Client, nil
	}
	if e.Roots == nil {
		return nil, errors.New("internal trust anchors unavailable")
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: e.Roots}
	clientCertPath, clientKeyPath := filepath.Join(e.Dir, ClientCertFile), filepath.Join(e.Dir, ClientKeyFile)
	if filepath.Base(certPath) != ClientCertFile || present(clientCertPath) {
		certificate, err := loadPair(clientCertPath, clientKeyPath)
		if err != nil {
			return nil, err
		}
		config.Certificates = []tls.Certificate{certificate}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: true}, Timeout: 10 * time.Second}, nil
}

func (e *Enroller) post(ctx context.Context, client *http.Client, path string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(e.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", requestToken())
	request.Header.Set("Idempotency-Key", requestToken())
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("workload certificate request: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
		var failure struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &failure)
		return nil, fmt.Errorf("workload certificate request rejected (%d %s)", response.StatusCode, failure.Error.Code)
	}
	var receipt struct {
		Data struct {
			CertificatePEM string `json:"certificatePem"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Data.CertificatePEM == "" {
		return nil, errors.New("workload certificate response invalid")
	}
	return []byte(receipt.Data.CertificatePEM), nil
}

// verify accepts only a certificate that chains to the current trust anchors and
// carries the key usage the file is for.
func (e *Enroller) verify(leaf *x509.Certificate) error {
	if e.Roots == nil {
		return errors.New("internal trust anchors unavailable")
	}
	usage := x509.ExtKeyUsageClientAuth
	if len(leaf.DNSNames) > 0 {
		usage = x509.ExtKeyUsageServerAuth
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: e.Roots, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return errors.New("issued workload certificate does not chain to the internal CA")
	}
	return nil
}

func parseCertificate(encoded []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(encoded)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("invalid workload certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func loadPair(certPath, keyPath string) (tls.Certificate, error) {
	certificate, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load workload certificate: %w", err)
	}
	return certificate, nil
}

// current accepts installed material only when it matches the key on disk and
// still has more than half of its lifetime left.
func current(certPath string, key *ecdsa.PrivateKey) bool {
	encoded, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	leaf, err := parseCertificate(encoded)
	if err != nil {
		return false
	}
	if key != nil {
		public, ok := leaf.PublicKey.(*ecdsa.PublicKey)
		if !ok || !public.Equal(&key.PublicKey) {
			return false
		}
	}
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	return lifetime > 0 && time.Until(leaf.NotAfter) > lifetime/2
}

// present reports whether the file exists and parses as a certificate. Renewal
// uses it instead of current(): a certificate past half-life must be renewed,
// not treated as absent (the bootstrap token is one-time and already consumed).
func present(certPath string) bool {
	encoded, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	_, err = parseCertificate(encoded)
	return err == nil
}

func loadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	encoded, err := os.ReadFile(path)
	if err == nil {
		block, _ := pem.Decode(encoded)
		if block == nil {
			return nil, errors.New("invalid workload key")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid workload key")
		}
		key, ok := parsed.(*ecdsa.PrivateKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil, errors.New("unsupported workload key")
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read workload key: %w", err)
	}
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

func requestToken() string { return hex.EncodeToString(randBytes(16)) }

func randBytes(n int) []byte {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return buf
}

// writeInPlace rewrites a file without replacing the inode, so a file watcher
// keeps observing the path instead of a removed inode.
func writeInPlace(path string, data []byte, mode os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync %s: %w", filepath.Base(path), err)
	}
	return file.Close()
}