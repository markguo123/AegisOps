package k8sgateway

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"k8s.io/client-go/rest"
)

// ServeBoundResource forwards one authorized non-upgrade target request. The
// resolver owns target selection and must supply a fresh request authorizer.
func ServeBoundResource(w http.ResponseWriter, r *http.Request, target BoundTarget) {
	if target.Release != nil {
		defer target.Release()
	}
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
		policyRequest := r
		if target.SecretMetadataOnly && target.ModifyResponse != nil && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/secrets") {
			policyRequest = r.Clone(r.Context())
			copyURL := *r.URL
			policyRequest.URL = &copyURL
			policyRequest.URL.Path = strings.TrimSuffix(r.URL.Path, "/secrets") + "/configmaps"
		}
		if target.ConstrainedCreate && r.Method == http.MethodPost {
			policyRequest = r.Clone(r.Context())
			copyURL := *r.URL
			policyRequest.URL = &copyURL
			policyRequest.Method = "GET"
			if strings.Contains(copyURL.Path, "/secrets") {
				policyRequest.URL.Path = strings.TrimSuffix(copyURL.Path, "/secrets") + "/configmaps"
			}
		}
		if err := proxyRequestPolicy(policyRequest, !target.Operation); err != nil {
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
			if target.RewriteRequest != nil {
				_ = target.RewriteRequest(pr.Out)
			}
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
			if target.ModifyResponse != nil {
				return target.ModifyResponse(response)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			proxyError(w, 502, "CLUSTER_UNAVAILABLE: bound target transport failed")
		},
	}
	proxy.ServeHTTP(w, r)
}
