package k8sgateway

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"

	"k8s.io/client-go/rest"
)

// ServeBoundResource forwards one authorized non-upgrade target request. The
// resolver owns target selection and must supply a fresh request authorizer.
func ServeBoundResource(w http.ResponseWriter, r *http.Request, target BoundTarget) {
	if target.Config == nil || target.Authorize == nil || target.Validate == nil {
		proxyError(w, 503, "TOOL_UNAVAILABLE: target authorization unavailable")
		return
	}
	upstream, err := url.Parse(target.Config.Host)
	if err != nil || upstream.Hostname() == "" || (upstream.Scheme != "https" && upstream.Scheme != "http") ||
		upstream.User != nil || upstream.RawQuery != "" || upstream.Fragment != "" {
		proxyError(w, 503, "TOOL_UNAVAILABLE: invalid target endpoint")
		return
	}
	transport, err := rest.TransportFor(target.Config)
	if err != nil {
		proxyError(w, 503, "TOOL_UNAVAILABLE: target transport unavailable")
		return
	}
	if !(target.ConstrainedUpdate && r.Method == http.MethodPut) {
		if err := proxyRequestPolicy(r, true); err != nil {
			proxyError(w, 403, "POLICY_DENIED: unsupported target request")
			return
		}
	}
	if err := target.Authorize(r); err != nil {
		switch {
		case errors.Is(err, ErrDispatchConflict):
			proxyError(w, 409, "DISPATCH_CONFLICT: bound write already admitted")
		case errors.Is(err, ErrAuthorityUnavailable):
			proxyError(w, 503, "TOOL_UNAVAILABLE: target authority unavailable")
		default:
			proxyError(w, 403, "SCOPE_DENIED: bound target denied")
		}
		return
	}
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			// Only representation headers cross into the cluster transport.
			pr.Out.Header = make(http.Header)
			for _, name := range []string{"Content-Type", "Accept"} {
				if value := pr.In.Header.Get(name); value != "" {
					pr.Out.Header.Set(name, value)
				}
			}
		},
		ModifyResponse: func(response *http.Response) error {
			if response.StatusCode >= 300 && response.StatusCode < 400 {
				return fmt.Errorf("target redirected")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			proxyError(w, 502, "CLUSTER_UNAVAILABLE: bound target transport failed")
		},
	}
	proxy.ServeHTTP(w, r)
}
