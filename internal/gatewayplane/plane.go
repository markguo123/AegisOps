// Package gatewayplane assembles the V5 exec Gateway as its own service. The
// Gateway is the only component that holds and decrypts target cluster
// credentials, so it is a separate Deployment with its own blast radius: it
// terminates worker mTLS for pods/exec, and it accepts the API's revocation
// stream cut on the same listener.
//
// Its certificates are not pre-provisioned. The workload CA signer stays in the
// API process, so this plane enrolls once with a one-time bootstrap token, asks
// for a listener certificate covering the names the operator allowlisted, and
// then renews both at half-life.
package gatewayplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlapi"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

const (
	caBundleFile        = "ca.crt"
	maintenanceInterval = time.Minute
	readyPath           = "/readyz"
)

// Options carries the composition-root dependencies. Exec and Trust are
// required in production; a nil Exec fails closed with 503 instead of proxying
// an unauthorized upgrade.
type Options struct {
	Config   config.PlatformGatewayConfig
	Enroller *workloadidentity.Enroller
	Trust    func(context.Context) ([]byte, error)
	Store    store.Store
	Exec     k8sgateway.ExecAccessAuthorizer
	Resource http.Handler
	Logger   *slog.Logger
}

type Plane struct {
	instance string
	addr     string
	dir      string
	enrol    *workloadidentity.Enroller
	trust    func(context.Context) ([]byte, error)
	store    store.WorkloadIdentityStore
	tls      *controlapi.WorkloadTLS
	streams  *k8sgateway.StreamRegistry
	handler  http.Handler
	server   *http.Server
	listener net.Listener
	failure  chan error
	done     chan struct{}
	logger   *slog.Logger
}

// New builds the Gateway without touching the network: it provisions trust and
// certificates, then mounts the exec proxy and the revocation route.
func New(ctx context.Context, opts Options) (*Plane, error) {
	if opts.Enroller == nil || opts.Trust == nil {
		return nil, errors.New("exec gateway requires a workload enroller and internal trust")
	}
	if strings.TrimSpace(opts.Config.Addr) == "" || strings.TrimSpace(opts.Config.StateDir) == "" {
		return nil, errors.New("exec gateway requires a listen address and state directory")
	}
	registry, ok := opts.Store.(store.WorkloadIdentityStore)
	if !ok {
		return nil, errors.New("store does not implement workload identity storage")
	}
	if opts.Enroller.Dir != strings.TrimSpace(opts.Config.StateDir) {
		return nil, errors.New("workload enroller state directory must match platform.gateway.state_dir")
	}
	instance := strings.TrimSpace(opts.Config.Instance)
	if instance == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			return nil, errors.New("cannot determine exec gateway instance name")
		}
		instance = strings.ToLower(host)
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	dir := strings.TrimSpace(opts.Config.StateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare gateway state directory: %w", err)
	}
	bundle, err := opts.Trust(ctx)
	if err != nil {
		return nil, fmt.Errorf("load internal trust bundle: %w", err)
	}
	if err := writeInPlace(dir+string(os.PathSeparator)+caBundleFile, bundle, 0o644); err != nil {
		return nil, err
	}
	if _, err := opts.Enroller.ClientCertificate(ctx); err != nil {
		return nil, err
	}
	if _, err := opts.Enroller.ServingCertificate(ctx); err != nil {
		return nil, err
	}
	pool, err := pool(bundle)
	if err != nil {
		return nil, err
	}
	material, err := controlapi.NewWorkloadTLS(
		dir+string(os.PathSeparator)+caBundleFile,
		dir+string(os.PathSeparator)+workloadidentity.ServingCertFile,
		dir+string(os.PathSeparator)+workloadidentity.ServingKeyFile,
	)
	if err != nil {
		return nil, err
	}
	streams := k8sgateway.NewStreamRegistry()
	exec := k8sgateway.ExecProxy{Authority: opts.Exec, Streams: streams}
	revocations := k8sgateway.RevocationHandler{
		Identity: workloadidentity.Authenticator{Roots: pool, CurrentRoots: currentRoots(opts.Trust), Domain: opts.Config.TrustDomain, Audience: "api", Active: registry.WorkloadCertificateActive},
		Streams:  streams,
		Instance: instance,
	}
	mux := http.NewServeMux()
	mux.Handle(readyPath, ready{instance: instance})
	mux.Handle("/internal/v1/access-leases/", revocations)
	if opts.Resource != nil {
		mux.Handle("/gateway/v1/secret-reveal", opts.Resource)
	}
	mux.HandleFunc("/gateway/v1/clusters/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exec") || r.Header.Get("Upgrade") != "" || opts.Resource == nil {
			exec.ServeHTTP(w, r)
			return
		}
		opts.Resource.ServeHTTP(w, r)
	})
	return &Plane{instance: instance, addr: strings.TrimSpace(opts.Config.Addr), dir: dir, enrol: opts.Enroller, trust: opts.Trust, store: registry,
		tls: material, streams: streams, handler: mux, logger: logger}, nil
}

// Handler exposes the mounted routes so a test or a sidecar can reuse them.
func (p *Plane) Handler() http.Handler { return p.handler }

// Start binds the listener and begins serving, returning the effective address.
func (p *Plane) Start(ctx context.Context) (net.Addr, error) {
	listener, err := net.Listen("tcp", p.addr)
	if err != nil {
		return nil, fmt.Errorf("listen exec gateway: %w", err)
	}
	p.listener = listener
	p.failure = make(chan error, 1)
	p.done = make(chan struct{})
	server := &http.Server{Handler: p.handler, TLSConfig: p.tls.ServerConfig(), ReadHeaderTimeout: 10 * time.Second}
	p.server = server
	go p.tls.Run(ctx)
	go p.enrol.Maintain(ctx, currentRoots(p.trust))
	go p.maintain(ctx)
	go func() {
		defer close(p.done)
		err := server.Serve(tls.NewListener(listener, server.TLSConfig))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.failure <- err
		}
	}()
	p.logger.Info("exec gateway listening", "addr", listener.Addr().String(), "instance", p.instance)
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

// Shutdown stops accepting new upgrades and waits for in-flight handlers.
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

// maintain rewrites the trust bundle so a staged CA rotation is observed without
// a restart. Certificates renew through Enroller.Maintain.
func (p *Plane) maintain(ctx context.Context) {
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			bundle, err := p.trust(ctx)
			if err != nil {
				p.logger.Warn("internal trust refresh failed", "error", err)
				continue
			}
			if err := writeInPlace(p.dir+string(os.PathSeparator)+caBundleFile, bundle, 0o644); err != nil {
				p.logger.Warn("internal trust refresh failed", "error", err)
			}
		}
	}
}

type ready struct{ instance string }

func (h ready) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "gatewayId": h.instance})
}

func currentRoots(trust func(context.Context) ([]byte, error)) func(context.Context) (*x509.CertPool, error) {
	return func(ctx context.Context) (*x509.CertPool, error) {
		bundle, err := trust(ctx)
		if err != nil {
			return nil, err
		}
		return pool(bundle)
	}
}

func pool(bundle []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		return nil, errors.New("internal trust bundle is empty")
	}
	return pool, nil
}

func writeInPlace(path string, data []byte, mode os.FileMode) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(data) {
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	return file.Close()
}
