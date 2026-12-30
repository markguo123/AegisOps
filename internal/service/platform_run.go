package service

import (
	"context"
	"encoding/json"
	"errors"
	"k8s.io/client-go/tools/clientcmd"
	clientapi "k8s.io/client-go/tools/clientcmd/api"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type PlatformAccess struct {
	ScanLeases store.ScanAccessLeaseStore
	Grants     *authz.Service
	Clusters   *cluster.Service
	Observe    func(context.Context, string, string, k8sgateway.RequestRecord) error
	// VerifySession rechecks the original Web session bound to a scan lease.
	// Required whenever a scan lease carries a session hash.
	VerifySession func(ctx context.Context, sessionHash, actorID string) error
}

// CheckCoverage authorizes Runtime admission without resolving target bytes.
// Runtime tools obtain their own versioned access leases through control API.
func (p PlatformAccess) CheckCoverage(ctx context.Context, uid string, c authz.Coverage, active func(context.Context) error) error {
	if p.Grants == nil || uid == "" || c.ClusterID == "" {
		return errors.New("SCOPE_DENIED: incomplete Runtime scope")
	}
	if active == nil {
		return errors.New("SCOPE_DENIED: missing actor verification")
	}
	if err := active(ctx); err != nil {
		return err
	}
	access, err := p.Grants.EffectiveAccess(ctx, uid, c.ClusterID)
	if err != nil {
		return err
	}
	if !c.CoveredBy(access) {
		return errors.New("SCOPE_DENIED: access to this data has changed")
	}
	return nil
}

type BoundRun struct {
	ScanRequestCount  func() uint64
	WrapScanTransport func(http.RoundTripper) http.RoundTripper
	GatewayAuthorizer k8sgateway.RequestAuthorizer
	CoverageSnapshot  func() []byte
	CredentialVersion string
	Path              string
	Close             func()
	// closeScanTransport releases local scan resources without changing the shared lease.
	closeScanTransport func()
	Access             func(context.Context) (*authz.EffectiveAccess, error)
}

// Watch cancels idle runs, including runs waiting for approval or model output, on revocation.
func (b BoundRun) Watch(ctx context.Context, cancel context.CancelFunc) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		changed := authz.AuthorizationChanges()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := b.Access(ctx); err != nil {
				cancel()
				return
			}
		case <-changed:
			if _, err := b.Access(ctx); err != nil {
				cancel()
				return
			}
		}
	}
}
func (b BoundRun) CheckRequest(r *http.Request) error {
	if b.GatewayAuthorizer != nil {
		return b.GatewayAuthorizer.AuthorizeRequest(r)
	}
	a, err := b.Access(r.Context())
	if err != nil {
		return err
	}
	return a.CheckRequest(r)
}
func (p PlatformAccess) Bind(ctx context.Context, uid string, c authz.Coverage, active func(context.Context) error) (*BoundRun, error) {
	return p.bind(ctx, uid, c, active, "", 0, nil, "")
}

// BindScan gives the Scanner a separate read-only Gateway channel for a single run.
func (p PlatformAccess) BindScan(ctx context.Context, uid string, c authz.Coverage, active func(context.Context) error, runID string, ttl time.Duration) (*BoundRun, error) {
	if runID == "" || ttl <= 0 || p.ScanLeases == nil {
		return nil, errors.New("scan lease configuration required")
	}
	return p.bind(ctx, uid, c, active, runID, ttl, nil, "")
}

// BindScanSession binds the scan lease to the original Web session hash so a
// resumed channel on another replica can recheck that session.
func (p PlatformAccess) BindScanSession(ctx context.Context, uid, sessionHash string, c authz.Coverage, active func(context.Context) error, runID string, ttl time.Duration) (*BoundRun, error) {
	if runID == "" || ttl <= 0 || p.ScanLeases == nil {
		return nil, errors.New("scan lease configuration required")
	}
	if sessionHash == "" || p.VerifySession == nil {
		return nil, store.ErrScanLeaseDenied
	}
	return p.bind(ctx, uid, c, active, runID, ttl, nil, sessionHash)
}

// ResumeScan opens another Gateway channel using the same durable scan lease.
// The caller must recheck the original scan owner's session.
func (p PlatformAccess) ResumeScan(ctx context.Context, uid, runID string, active func(context.Context) error) (*BoundRun, error) {
	if p.ScanLeases == nil {
		return nil, store.ErrScanLeaseDenied
	}
	lease, err := p.ScanLeases.ActiveScanAccessLease(ctx, runID)
	if err != nil || lease.ActorID != uid {
		return nil, store.ErrScanLeaseDenied
	}
	if lease.SessionHash != "" {
		if p.VerifySession == nil || p.VerifySession(ctx, lease.SessionHash, uid) != nil {
			return nil, store.ErrScanLeaseDenied
		}
	}
	var coverage authz.Coverage
	if err := json.Unmarshal([]byte(lease.Coverage), &coverage); err != nil || coverage.ClusterID != lease.ClusterID {
		return nil, store.ErrScanLeaseDenied
	}
	return p.bind(ctx, uid, coverage, active, runID, 0, &lease, lease.SessionHash)
}

func (p PlatformAccess) bind(ctx context.Context, uid string, c authz.Coverage, active func(context.Context) error, scanRunID string, ttl time.Duration, existing *store.ScanAccessLease, sessionHash string) (*BoundRun, error) {
	if active == nil || p.Grants == nil || p.Clusters == nil {
		return nil, errors.New("target unavailable")
	}
	recorder := authz.NewCoverageRecorder(c)
	var cacheMu sync.Mutex
	var cached *authz.EffectiveAccess
	var cachedRevision uint64
	var refreshAt time.Time
	current := func(ctx context.Context) (*authz.EffectiveAccess, error) {
		if err := active(ctx); err != nil {
			return nil, err
		}
		cacheMu.Lock()
		defer cacheMu.Unlock()
		revision := authz.AuthorizationRevision()
		if cached == nil || cachedRevision != revision || !time.Now().Before(refreshAt) {
			a, err := p.Grants.EffectiveAccess(ctx, uid, c.ClusterID)
			if err != nil {
				return nil, err
			}
			if authz.AuthorizationRevision() != revision {
				return nil, errors.New("SCOPE_DENIED: authorization changed during refresh")
			}
			cached = a
			cachedRevision = revision
			ttl := 30 * time.Second
			if scanRunID != "" {
				ttl = 2 * time.Second
			}
			refreshAt = time.Now().Add(ttl)
		}
		a := cached
		if !c.CoveredBy(a) {
			return nil, errors.New("SCOPE_DENIED: access to this data has changed")
		}
		limited := c.Limit(a)
		limited.Observe = recorder.Observe
		return limited, nil
	}
	if _, err := current(ctx); err != nil {
		return nil, err
	}
	data, version, err := p.Clusters.ExecutionConfig(ctx, c.ClusterID)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	run := &BoundRun{CoverageSnapshot: recorder.JSON, CredentialVersion: version, Access: func(ctx context.Context) (*authz.EffectiveAccess, error) {
		v, err := p.Clusters.ExecutionVersion(ctx, c.ClusterID)
		if err != nil || v != version {
			return nil, errors.New("SCOPE_DENIED: target credentials changed")
		}
		return current(ctx)
	}}
	accessContext := &k8sgateway.AccessContext{Current: run.Access}
	if p.Observe != nil {
		accessContext.Observe = func(ctx context.Context, record k8sgateway.RequestRecord) error {
			return p.Observe(ctx, uid, c.ClusterID, record)
		}
	}
	run.GatewayAuthorizer = accessContext
	if scanRunID == "" {
		path, closeConfig, err := executor.TemporaryKubeconfig(data)
		if err != nil {
			return nil, err
		}
		run.Path, run.Close = path, closeConfig
		return run, nil
	}
	coverage, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		if err := p.ScanLeases.CreateScanAccessLease(ctx, store.ScanAccessLease{
			ScanRunID: scanRunID, ClusterID: c.ClusterID, ActorID: uid,
			CredentialVersion: version, Coverage: string(coverage), SessionHash: sessionHash, ExpiresAt: time.Now().Add(ttl),
		}); err != nil {
			return nil, err
		}
	} else if existing.CredentialVersion != version {
		return nil, store.ErrScanLeaseDenied
	}
	revoke := func() {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = p.ScanLeases.RevokeScanAccessLease(revokeCtx, scanRunID)
	}
	bound := false
	defer func() {
		if !bound && existing == nil {
			revoke()
		}
	}()
	checkAccess := run.Access
	run.Access = func(ctx context.Context) (*authz.EffectiveAccess, error) {
		lease, err := p.ScanLeases.ActiveScanAccessLease(ctx, scanRunID)
		if err != nil || lease.ClusterID != c.ClusterID || lease.ActorID != uid || lease.CredentialVersion != version || lease.Coverage != string(coverage) || lease.SessionHash != sessionHash {
			return nil, store.ErrScanLeaseDenied
		}
		if sessionHash != "" {
			if p.VerifySession == nil || p.VerifySession(ctx, sessionHash, uid) != nil {
				return nil, store.ErrScanLeaseDenied
			}
		}
		return checkAccess(ctx)
	}
	accessContext.Current = run.Access
	var requests atomic.Uint64
	run.ScanRequestCount = requests.Load
	target, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err != nil {
		return nil, errors.New("scan target configuration unavailable")
	}
	gateway := k8sgateway.NewInProcess(func(_ context.Context, clusterID string) (k8sgateway.BoundTarget, error) {
		if clusterID != c.ClusterID {
			return k8sgateway.BoundTarget{}, errors.New("scan target mismatch")
		}
		return k8sgateway.BoundTarget{Config: target, Authorize: func(r *http.Request) error {
			query, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || r.Method != http.MethodGet || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || query.Has("watch") || slices.Contains(strings.Split(r.URL.Path, "/"), "secrets") {
				return errors.New("POLICY_DENIED: unsupported scan request")
			}
			if err := run.CheckRequest(r); err != nil {
				return err
			}
			requests.Add(1)
			return nil
		}}, nil
	})
	channel, err := gateway.Open(context.WithoutCancel(ctx), k8sgateway.OpenRequest{TargetID: c.ClusterID, ExecutionID: scanRunID, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	cfg := clientapi.NewConfig()
	cfg.Clusters["scan"] = &clientapi.Cluster{Server: channel.Endpoint, CertificateAuthorityData: channel.CAData}
	cfg.AuthInfos["scan"] = &clientapi.AuthInfo{Token: channel.Token}
	cfg.Contexts["scan"] = &clientapi.Context{Cluster: "scan", AuthInfo: "scan"}
	cfg.CurrentContext = "scan"
	encoded, err := clientcmd.Write(*cfg)
	if err != nil {
		channel.Close()
		return nil, err
	}
	defer clear(encoded)
	path, closeConfig, err := executor.TemporaryKubeconfig(encoded)
	if err != nil {
		channel.Close()
		return nil, err
	}
	run.Path = path
	run.closeScanTransport = sync.OnceFunc(func() { channel.Close(); closeConfig() })
	run.Close = sync.OnceFunc(func() { run.closeScanTransport(); revoke() })
	if existing == nil {
		failover := &scanFailover{
			open: func(ctx context.Context) (*BoundRun, error) {
				return p.ResumeScan(ctx, uid, scanRunID, active)
			},
		}
		run.WrapScanTransport = failover.wrap
		run.ScanRequestCount = func() uint64 {
			return requests.Load() + failover.requestCount()
		}
		run.Close = sync.OnceFunc(func() { run.closeScanTransport(); revoke(); failover.close() })
	}
	bound = true

	return run, nil
}
