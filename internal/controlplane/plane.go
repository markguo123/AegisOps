// Package controlplane assembles the V5 internal service plane: the dedicated
// mTLS listener that serves the claims API for executors, runners and the exec
// Gateway. It owns the workload CA bootstrap, the listener certificate
// lifecycle and the second HTTP server, so the process entry point only decides
// whether the plane is enabled.
//
// The listener certificate is not pre-provisioned by an installer: the workload
// CA private key lives encrypted in platform settings (internal.workload /
// certificate_authority) and only this process can sign with it. On a fresh
// install no certificate exists yet, so there is nobody the API could
// authenticate an enrollment request to. This package therefore materializes
// ca.crt/server.crt/server.key in a persistent state directory, issues them from
// its own authority, and re-issues the serving certificate at half-life. Only
// mTLS peers are ever issued component certificates through the HTTP enrollment
// route.
package controlplane

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlapi"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/notifications"
	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

const (
	caBundleFile    = "ca.crt"
	servingCertFile = "server.crt"
	servingKeyFile  = "server.key"
	// maintenanceInterval bounds how long a rotated CA or an expiring serving
	// certificate can stay unknown to this process. Issuance itself is cheap: the
	// loop only re-signs when the remaining lifetime drops below half.
	maintenanceInterval = time.Minute
)

// Options carries the composition-root dependencies. Every field is required:
// the internal plane fails closed rather than serving an unauthenticated API.
type Options struct {
	Config         config.PlatformInternalConfig
	Store          store.Store
	Cipher         settings.SecretCipher
	Authorizer     *authz.Service
	Versions       executionworker.CredentialVersionSource
	Logger         *slog.Logger
	PodExecDenyOps []string
	CreateConfig   config.CreateConfig
	SecretAccess   string
}

// Plane is a started internal API listener plus its certificate maintenance.
type Plane struct {
	revealClient   *http.Client
	revealPeers    []notifications.Peer
	revealStore    store.Store
	revealVersions executionworker.CredentialVersionSource
	outputExpiry   func(context.Context, time.Time) error
	handler        *controlapi.Handler
	tls            *controlapi.WorkloadTLS
	authority      controlapi.AuthorityProvider
	registry       store.WorkloadIdentityStore
	instance       string
	spec           servingSpec
	broadcast      *notifications.Broadcaster
	logger         *slog.Logger

	listener net.Listener
	server   *http.Server
	failure  chan error
	done     chan struct{}
}

// servingSpec is everything the listener certificate depends on, resolved once
// at construction so issuance and renewal cannot drift apart.
type servingSpec struct {
	addr        string
	trustDomain string
	dir         string
	dnsNames    []string
	ips         []net.IP
}

// New builds the internal plane without touching the network. It boots the
// workload CA, materializes the listener certificate and assembles the claims
// handler from the same store the public API uses.
func New(ctx context.Context, opts Options) (*Plane, error) {
	if opts.Store == nil || opts.Cipher == nil || opts.Authorizer == nil || opts.Versions == nil {
		return nil, errors.New("internal control plane requires store, cipher, authorizer and credential versions")
	}
	if strings.TrimSpace(opts.Config.Addr) == "" || strings.TrimSpace(opts.Config.StateDir) == "" {
		return nil, errors.New("internal control plane requires a listen address and state directory")
	}
	registry, ok := opts.Store.(store.WorkloadIdentityStore)
	if !ok {
		return nil, errors.New("store does not implement workload identity storage")
	}
	ledger, ok := opts.Store.(store.ExecutionClaimAPIStore)
	if !ok {
		return nil, errors.New("store does not implement execution claim storage")
	}
	runtimeStore, ok := opts.Store.(executioncontrol.RuntimeStore)
	if !ok {
		return nil, errors.New("store does not implement runtime control storage")
	}
	controlStore, ok := opts.Store.(executioncontrol.Store)
	if !ok {
		return nil, errors.New("store does not implement execution control storage")
	}
	instance := strings.TrimSpace(opts.Config.Instance)
	if instance == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			return nil, errors.New("cannot determine internal API instance name")
		}
		instance = strings.ToLower(host)
	}
	spec, err := listenerSpec(opts.Config, instance)
	if err != nil {
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	authority := controlapi.AuthorityProvider{Settings: opts.Store.Settings(), Registry: registry, Cipher: opts.Cipher, TrustDomain: opts.Config.TrustDomain}
	if err := authority.Initialize(ctx); err != nil {
		return nil, fmt.Errorf("initialize workload CA: %w", err)
	}
	if err := os.MkdirAll(spec.dir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare internal state directory: %w", err)
	}
	if err := materialize(ctx, authority, registry, instance, spec); err != nil {
		return nil, err
	}
	workloadTLS, err := controlapi.NewWorkloadTLS(filepath.Join(spec.dir, caBundleFile), filepath.Join(spec.dir, servingCertFile), filepath.Join(spec.dir, servingKeyFile))
	if err != nil {
		return nil, err
	}
	clientCAs, err := authority.CurrentClientCAs(ctx)
	if err != nil {
		return nil, fmt.Errorf("load workload trust anchors: %w", err)
	}
	peers, err := gatewayPeers(opts.Config)
	if err != nil {
		return nil, err
	}
	var broadcast *notifications.Broadcaster
	if len(peers) > 0 {
		outbox, ok := opts.Store.(notifications.RevocationStore)
		if !ok {
			return nil, errors.New("store does not implement outbox revocation broadcast storage")
		}
		broadcast = &notifications.Broadcaster{
			Store:    outbox,
			Peers:    peers,
			Delivery: notifications.HTTPDelivery{Client: workloadClient(spec.dir, workloadTLS.CurrentClientCAs)},
		}
		logger.Info("revocation broadcast enabled", "replicas", len(peers))
	}
	controlService, err := executioncontrol.NewClusterService(controlStore, opts.Authorizer, opts.Versions)
	if err != nil {
		return nil, err
	}
	controlService.PodExecDenyOps = opts.PodExecDenyOps
	controlService.CreateConfig = opts.CreateConfig
	controlService.SecretAccess = opts.SecretAccess
	relay, err := runtimeRelays(opts.Config.APIStreamPeers, workloadClient(spec.dir, workloadTLS.CurrentClientCAs))
	if err != nil {
		return nil, err
	}
	handler, err := controlapi.New(ledger, controlapi.Config{
		RuntimeRelay:      relay,
		Runtime:           &executioncontrol.RuntimeService{Store: runtimeStore, Authorizer: opts.Authorizer},
		Authority:         &authority,
		Instance:          instance,
		ClientCAs:         clientCAs,
		TrustDomain:       opts.Config.TrustDomain,
		CertificateActive: registry.WorkloadCertificateActive,
		CurrentClientCAs:  workloadTLS.CurrentClientCAs,
		ExecutionControl:  controlService,
		ServingNames:      opts.Config.Names,
	})
	if err != nil {
		return nil, err
	}
	var outputExpiry func(context.Context, time.Time) error
	if outputs, ok := opts.Store.(interface {
		ExpireExecutionOutputs(context.Context, time.Time) error
	}); ok {
		outputExpiry = outputs.ExpireExecutionOutputs
	}
	return &Plane{revealClient: workloadClient(spec.dir, workloadTLS.CurrentClientCAs), revealPeers: peers, revealStore: opts.Store, revealVersions: opts.Versions, outputExpiry: outputExpiry, handler: handler, tls: workloadTLS, authority: authority, registry: registry, instance: instance, spec: spec, broadcast: broadcast, logger: logger}, nil
}

// gatewayPeers turns the configured replica list into delivery targets. The
// principal is derived from the trust domain and the replica instance, matching
// what that Gateway enrolls as; a misconfigured entry fails startup instead of
// leaving an unrevocable replica behind.
func gatewayPeers(cfg config.PlatformInternalConfig) ([]notifications.Peer, error) {
	peers := make([]notifications.Peer, 0, len(cfg.Gateways))
	for _, gateway := range cfg.Gateways {
		peer := notifications.Peer{
			ID:        gateway.Instance,
			Principal: "spiffe://" + cfg.TrustDomain + "/gateway/gateway/" + gateway.Instance,
			Endpoint:  gateway.Endpoint,
		}
		if _, err := notifications.Group(peer); err != nil {
			return nil, fmt.Errorf("platform.internal.gateways instance %q: %w", gateway.Instance, err)
		}
		peers = append(peers, peer)
	}
	return peers, nil
}

// Handler exposes the assembled claims handler so the same process can deliver
// committed outbox notifications without opening a second code path.
func (p *Plane) Handler() *controlapi.Handler { return p.handler }

// Start binds the listener and begins serving. The returned address is the
// effective one (port 0 resolves to the kernel-chosen port), which keeps tests
// and sidecar-style deployments from guessing.
func (p *Plane) Start(ctx context.Context) (net.Addr, error) {
	listener, err := net.Listen("tcp", p.spec.addr)
	if err != nil {
		return nil, fmt.Errorf("listen internal API: %w", err)
	}
	p.listener = listener
	p.failure = make(chan error, 1)
	p.done = make(chan struct{})
	// EnrollmentServerConfig keeps client-certificate verification on, but does
	// not demand a peer certificate at the TLS layer: the bootstrap exchange has
	// no component identity yet and the ordinary routes enforce mTLS in the
	// handler.
	server := &http.Server{Handler: p.handler, TLSConfig: p.tls.EnrollmentServerConfig(), ReadHeaderTimeout: 10 * time.Second}
	p.server = server
	go p.tls.Run(ctx)
	go p.maintain(ctx)
	if p.broadcast != nil {
		go func() {
			if err := p.broadcast.Run(ctx); err != nil {
				p.logger.Warn("revocation broadcast stopped", "error", err)
			}
		}()
	}
	go func() {
		defer close(p.done)
		err := server.Serve(tls.NewListener(listener, server.TLSConfig))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.failure <- err
		}
	}()
	p.logger.Info("internal control API listening", "addr", listener.Addr().String(), "instance", p.instance, "trust_domain", p.spec.trustDomain)
	return listener.Addr(), nil
}

// Run starts the plane and blocks until the context ends or serving fails.
func (p *Plane) Run(ctx context.Context) error {
	if _, err := p.Start(ctx); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return p.Shutdown(shutdownCtx)
	case err := <-p.failure:
		return err
	}
}

// Shutdown stops accepting requests and waits for in-flight handlers.
func (p *Plane) Shutdown(ctx context.Context) error {
	if p.server == nil {
		return nil
	}
	err := p.server.Shutdown(ctx)
	if p.done != nil {
		<-p.done
	}
	return err
}

// maintain refreshes the CA bundle and re-issues the serving certificate before
// it expires. Failures are logged and retried: a transient database or disk
// error must not take a working listener down, and the previously loaded
// material keeps serving until the next successful write.
func (p *Plane) maintain(ctx context.Context) {
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if p.outputExpiry != nil {
				if err := p.outputExpiry(ctx, now); err != nil {
					p.logger.Warn("execution output expiry failed", "error", err)
				}
			}
			if err := refresh(ctx, p.authority, p.registry, p.instance, p.spec); err != nil {
				p.logger.Warn("internal certificate maintenance failed", "error", err)
			}
		}
	}
}

// materialize guarantees that the three files exist and are consistent before
// the listener is created, because dynamiccertificates refuses to start without
// readable content.
func materialize(ctx context.Context, authority controlapi.AuthorityProvider, registry store.WorkloadIdentityStore, instance string, spec servingSpec) error {
	bundle, err := authority.TrustBundle(ctx)
	if err != nil {
		return fmt.Errorf("export workload trust bundle: %w", err)
	}
	if err := writeInPlace(filepath.Join(spec.dir, caBundleFile), bundle, 0o644); err != nil {
		return err
	}
	previous := fingerprintOf(filepath.Join(spec.dir, servingCertFile))
	if !servingCertificateCurrent(authority, spec) {
		if err := issueServing(ctx, authority, instance, spec); err != nil {
			return err
		}
	}
	return publishListenerIdentity(ctx, registry, spec.trustDomain, instance, installedCertificate(spec), previous)
}

// refresh rewrites the CA bundle (rotation is observed on the next handshake) and
// renews the serving certificate once less than half of its lifetime remains.
func refresh(ctx context.Context, authority controlapi.AuthorityProvider, registry store.WorkloadIdentityStore, instance string, spec servingSpec) error {
	bundle, err := authority.TrustBundle(ctx)
	if err != nil {
		return fmt.Errorf("refresh workload trust bundle: %w", err)
	}
	if err := writeInPlace(filepath.Join(spec.dir, caBundleFile), bundle, 0o644); err != nil {
		return err
	}
	previous := fingerprintOf(filepath.Join(spec.dir, servingCertFile))
	if !servingCertificateCurrent(authority, spec) {
		if err := issueServing(ctx, authority, instance, spec); err != nil {
			return err
		}
	}
	return publishListenerIdentity(ctx, registry, spec.trustDomain, instance, installedCertificate(spec), previous)
}

// installedCertificate reads the certificate the listener currently uses.
func installedCertificate(spec servingSpec) []byte {
	encoded, err := os.ReadFile(filepath.Join(spec.dir, servingCertFile))
	if err != nil {
		return nil
	}
	return encoded
}

// servingCertificateCurrent accepts the installed pair only when it chains to a
// currently trusted anchor, still has more than half its lifetime left, matches
// the key on disk and covers the configured names. Anything else is re-issued:
// a certificate from a retired CA would keep the listener alive while every
// freshly enrolled component rejects it at handshake time.
func servingCertificateCurrent(authority controlapi.AuthorityProvider, spec servingSpec) bool {
	leaf := currentLeaf(filepath.Join(spec.dir, servingCertFile))
	if leaf == nil {
		return false
	}
	if _, err := tls.LoadX509KeyPair(filepath.Join(spec.dir, servingCertFile), filepath.Join(spec.dir, servingKeyFile)); err != nil {
		return false
	}
	issuer, err := authority.Issuer(context.Background())
	if err != nil || issuer.RenewalRoots == nil {
		return false
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: issuer.RenewalRoots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return false
	}
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	if lifetime <= 0 || time.Until(leaf.NotAfter) <= lifetime/2 {
		return false
	}
	return leafCovers(leaf, spec)
}

func leafCovers(leaf *x509.Certificate, spec servingSpec) bool {
	for _, want := range spec.dnsNames {
		matched := false
		for _, have := range leaf.DNSNames {
			if have == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, want := range spec.ips {
		matched := false
		for _, have := range leaf.IPAddresses {
			if have.Equal(want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func issueServing(ctx context.Context, authority controlapi.AuthorityProvider, instance string, spec servingSpec) error {
	issuer, err := authority.Issuer(ctx)
	if err != nil {
		return fmt.Errorf("load workload signer: %w", err)
	}
	keyPath, certPath := filepath.Join(spec.dir, servingKeyFile), filepath.Join(spec.dir, servingCertFile)
	key, err := loadOrCreateKey(keyPath)
	if err != nil {
		return err
	}
	certificate, _, err := issuer.IssueServing(instance, key, spec.dnsNames, spec.ips)
	if err != nil {
		return fmt.Errorf("issue internal listener certificate: %w", err)
	}
	if err := writeInPlace(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(key)}), 0o600); err != nil {
		return err
	}
	// The key is written before the certificate: if the process dies in between,
	// the next start rewrites both, and while running the dynamic controller keeps
	// serving the previously loaded pair until it sees a matching cert and key.
	return writeInPlace(certPath, certificate, 0o644)
}

// listenerSpec resolves the SAN set from the configured names, the instance and
// the actual bind address. Loopback is always included so a local health check
// or a same-host component does not need an extra configuration entry.
func listenerSpec(cfg config.PlatformInternalConfig, instance string) (servingSpec, error) {
	spec := servingSpec{addr: strings.TrimSpace(cfg.Addr), trustDomain: cfg.TrustDomain, dir: cfg.StateDir}
	names := []string{"localhost", instance}
	if host, err := os.Hostname(); err == nil {
		names = append(names, strings.ToLower(host))
	}
	names = append(names, cfg.Names...)
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if ip := net.ParseIP(name); ip != nil {
			spec.ips = appendIP(spec.ips, ip)
			continue
		}
		if !validName(name) {
			return servingSpec{}, fmt.Errorf("platform.internal.dns_names contains an invalid name %q", name)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		spec.dnsNames = append(spec.dnsNames, name)
	}
	if host, _, err := net.SplitHostPort(spec.addr); err == nil && host != "" && host != "0.0.0.0" && host != "::" {
		if ip := net.ParseIP(host); ip != nil {
			spec.ips = appendIP(spec.ips, ip)
		} else if validName(host) && !seen[host] {
			seen[host] = true
			spec.dnsNames = append(spec.dnsNames, host)
		}
	}
	spec.ips = appendIP(spec.ips, net.IPv4(127, 0, 0, 1))
	spec.ips = appendIP(spec.ips, net.IPv6loopback)
	if len(spec.dnsNames) > 16 || len(spec.ips) > 16 {
		return servingSpec{}, errors.New("platform.internal listener advertises too many names")
	}
	return spec, nil
}

func appendIP(ips []net.IP, ip net.IP) []net.IP {
	for _, have := range ips {
		if have.Equal(ip) {
			return ips
		}
	}
	return append(ips, ip)
}

func validName(name string) bool {
	if len(name) == 0 || len(name) > 253 || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func loadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	encoded, err := os.ReadFile(path)
	if err == nil {
		block, _ := pem.Decode(encoded)
		if block == nil {
			return nil, errors.New("invalid internal listener key")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid internal listener key")
		}
		key, ok := parsed.(*ecdsa.PrivateKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil, errors.New("unsupported internal listener key")
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read internal listener key: %w", err)
	}
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

func mustPKCS8(key *ecdsa.PrivateKey) []byte {
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		// An ECDSA P-256 key always has a PKCS#8 encoding; failing here means the
		// process is already broken.
		panic(err)
	}
	return encoded
}

func currentLeaf(path string) *x509.Certificate {
	encoded, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(encoded)
	if block == nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}

// writeInPlace rewrites a file without replacing the inode: the Kubernetes
// dynamic certificate controller watches the file, and a rename would leave the
// watch on the old inode while the process keeps serving stale content.
func writeInPlace(path string, data []byte, mode os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(data) {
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
