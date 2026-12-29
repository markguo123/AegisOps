package k8sgateway

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"k8s.io/apimachinery/pkg/util/httpstream"
	upstream "k8s.io/apimachinery/pkg/util/proxy"
	"k8s.io/client-go/rest"
)

// ExecProxyAccess is private Gateway state, never an RPC payload. Validate must
// recheck current authorization and the Pod UID/container instance. Admit
// must persist the single dispatch before the proxy can contact the target.
// Config is resolved only inside Gateway from its bound credentials.
type ExecProxyAccess struct {
	LeaseID, ClusterID, Namespace, Pod, PodUID, Container, ContainerID, ArgvDigest string
	ExpiresAt                                                                      time.Time
	Config                                                                         *rest.Config
	Validate                                                                       func(context.Context) error
	Admit                                                                          func(context.Context) error
}
type ExecAccessAuthorizer interface {
	AuthorizeExec(*http.Request) (ExecProxyAccess, error)
}
type ExecProxy struct {
	Authority ExecAccessAuthorizer
	Streams   *StreamRegistry
}
type proxyResponder struct{}

func (proxyResponder) Error(w http.ResponseWriter, _ *http.Request, _ error) {
	proxyError(w, 502, "CLUSTER_UNAVAILABLE: exec transport unavailable")
}

func (h ExecProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Authority == nil || h.Streams == nil {
		proxyError(w, 503, "TOOL_UNAVAILABLE: exec gateway unavailable")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		proxyError(w, 403, "POLICY_DENIED: unsupported exec method")
		return
	}
	protocol := strings.ToLower(r.Header.Get("Upgrade"))
	if !httpstream.IsUpgradeRequest(r) || (r.Method == http.MethodGet && protocol != "websocket") || (r.Method == http.MethodPost && protocol != "spdy/3.1") {
		proxyError(w, 403, "POLICY_DENIED: exec requires controlled upgrade")
		return
	}
	if r.URL.IsAbs() || r.URL.EscapedPath() != r.URL.Path || r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		proxyError(w, 403, "POLICY_DENIED: invalid exec transport")
		return
	}
	access, err := h.Authority.AuthorizeExec(r)
	if err != nil {
		proxyError(w, 403, "SCOPE_DENIED: exec access denied")
		return
	}
	expected := "/gateway/v1/clusters/" + access.ClusterID + "/api/v1/namespaces/" + access.Namespace + "/pods/" + access.Pod + "/exec"
	if access.Config == nil || access.Validate == nil || access.Admit == nil || access.LeaseID == "" || access.PodUID == "" || access.ContainerID == "" || r.URL.Path != expected || !execQueryMatches(r.URL.RawQuery, access) {
		proxyError(w, 403, "TARGET_ISOLATION_DENIED: exec binding mismatch")
		return
	}
	if err := access.Validate(r.Context()); err != nil {
		proxyError(w, 403, "SCOPE_DENIED: exec context invalidated")
		return
	}
	location, err := url.Parse(access.Config.Host)
	if err != nil || location.Host == "" || (location.Scheme != "http" && location.Scheme != "https") || location.User != nil || location.RawQuery != "" || location.Fragment != "" {
		proxyError(w, 403, "TARGET_ISOLATION_DENIED: invalid bound endpoint")
		return
	}
	location.Path = strings.TrimSuffix(location.Path, "/") + "/api/v1/namespaces/" + url.PathEscape(access.Namespace) + "/pods/" + url.PathEscape(access.Pod) + "/exec"
	location.RawQuery = r.URL.RawQuery
	connections := &proxyConnections{}
	release, err := h.Streams.Register(access.LeaseID, access.ExpiresAt, connections.close)
	if err != nil {
		proxyError(w, 403, "SCOPE_DENIED: exec lease revoked")
		return
	}
	defer release()
	ctx, cancel := context.WithDeadline(r.Context(), access.ExpiresAt)
	defer cancel()
	stop := context.AfterFunc(ctx, connections.close)
	defer stop()
	cfg := rest.CopyConfig(access.Config)
	dial := cfg.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	cfg.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := connections.add(conn); err != nil {
			return nil, err
		}
		return conn, nil
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		proxyError(w, 503, "TOOL_UNAVAILABLE: target transport unavailable")
		return
	}
	request := r.Clone(ctx)
	request.Header = request.Header.Clone()
	for key := range request.Header {
		lower := strings.ToLower(key)
		if lower == "authorization" || lower == "cookie" || lower == "proxy-authorization" || strings.HasPrefix(lower, "impersonate-") || strings.HasPrefix(lower, "x-remote-") || strings.HasPrefix(lower, "x-forwarded-") || strings.HasPrefix(lower, "x-aegisops-") {
			request.Header.Del(key)
		}
	}
	// MirrorRequest applies the client-go credential wrappers to the upgrade
	// request without sending a second request or reimplementing SPDY/WebSocket.
	wrapped, err := rest.HTTPWrappersForConfig(cfg, upstream.MirrorRequest)
	if err != nil {
		proxyError(w, 503, "TOOL_UNAVAILABLE: target credentials unavailable")
		return
	}
	handler := upstream.NewUpgradeAwareHandler(location, transport, false, true, proxyResponder{})
	handler.UpgradeTransport = upstream.NewUpgradeRequestRoundTripper(transport, wrapped)
	handler.UseLocationHost = true
	// Recheck after transport setup, before the official proxy starts dialing.
	if err := access.Validate(ctx); err != nil {
		proxyError(w, 403, "SCOPE_DENIED: exec context invalidated")
		return
	}
	if err := access.Admit(ctx); err != nil {
		status := 503
		if errors.Is(err, ErrDispatchConflict) {
			status = 409
		}
		proxyError(w, status, "DISPATCH_CONFLICT: inspect original exec; do not resend")
		return
	}
	// Monitor the admitted stream. Initial dispatch has its own live authorization check.
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkCtx, release := context.WithTimeout(ctx, time.Second)
				err := access.Validate(checkCtx)
				release()
				if err != nil {
					connections.close()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-monitorDone }()
	handler.ServeHTTP(&registeredHijacker{ResponseWriter: w, connections: connections}, request)
}

func execQueryMatches(raw string, access ExecProxyAccess) bool {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	for key, values := range query {
		switch key {
		case "command":
			if len(values) == 0 || len(values) > 128 {
				return false
			}
		case "container":
			if len(values) != 1 || values[0] != access.Container {
				return false
			}
		case "stdin", "tty":
			if len(values) != 1 || values[0] != "false" {
				return false
			}
		case "stdout", "stderr":
			if len(values) != 1 || (values[0] != "true" && values[0] != "false") {
				return false
			}
		default:
			return false
		}
	}
	if query.Get("stdin") != "false" || query.Get("tty") != "false" || query.Get("container") == "" || len(query["command"]) == 0 {
		return false
	}
	bytes := 0
	for _, argument := range query["command"] {
		bytes += len(argument)
	}
	if bytes > 32<<10 {
		return false
	}
	return cmdplan.ArgvDigest(query["command"]) == access.ArgvDigest
}

type proxyConnections struct {
	mu      sync.Mutex
	stop    sync.Once
	stopped bool
	clients []net.Conn
	items   []net.Conn
}

func (g *proxyConnections) add(conn net.Conn) error {
	return g.addTo(false, conn)
}

func (g *proxyConnections) addClient(conn net.Conn) error {
	return g.addTo(true, conn)
}

func (g *proxyConnections) addTo(client bool, conn net.Conn) error {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		closeForced(conn)
		return ErrStreamLeaseRevoked
	}
	if client {
		g.clients = append(g.clients, conn)
	} else {
		g.items = append(g.items, conn)
	}
	g.mu.Unlock()
	return nil
}
func (g *proxyConnections) close() {
	g.stop.Do(func() {
		g.mu.Lock()
		g.stopped = true
		clients := g.clients
		g.clients = nil
		items := g.items
		g.items = nil
		g.mu.Unlock()
		// Abort the caller transport first so it cannot observe a clean EOF
		// forwarded from the upstream side of the proxy.
		for _, conn := range clients {
			closeForced(conn)
		}
		for _, conn := range items {
			closeForced(conn)
		}
	})
}

// closeForced aborts the transport instead of ending it with a graceful
// shutdown. Revocation and lease expiry must record an actual transport
// closure, never a completion handshake. Note that client-go maps the aborted
// SPDY streams to an empty terminal status, so the Worker side cannot tell this
// closure apart from a clean exit. That gap is a known, accepted limitation
// (owner decision 2026-12-25): the trigger window is narrow, upstream kubectl
// behaves the same, and exec results are already recorded as NotVerified. Do
// not add a second terminal-status protocol here without a new decision.
func closeForced(conn net.Conn) {
	for current := conn; current != nil; {
		if tcp, ok := current.(*net.TCPConn); ok {
			// Close the socket directly instead of the TLS wrapper: a TLS
			// close_notify would still look like a clean end of stream.
			_ = tcp.SetLinger(0)
			_ = tcp.Close()
			return
		}
		wrapped, ok := current.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		current = wrapped.NetConn()
	}
	_ = conn.Close()
}

type registeredHijacker struct {
	http.ResponseWriter
	connections *proxyConnections
}

func (w *registeredHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("upgrade unsupported")
	}
	conn, buffer, err := h.Hijack()
	if err != nil {
		return nil, nil, err
	}
	if err := w.connections.addClient(conn); err != nil {
		return nil, nil, err
	}
	return conn, buffer, nil
}
