package gatewayresolver

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// ServeHTTP exposes the Resolver on the Access Gateway listener without
// granting a general Kubernetes proxy or forwarding caller credentials.
func (r Resolver) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	const prefix = "/gateway/v1/clusters/"
	if request.URL.IsAbs() || request.URL.EscapedPath() != request.URL.Path ||
		request.URL.ForceQuery || request.Header.Get("Upgrade") != "" ||
		!strings.HasPrefix(request.URL.Path, prefix) ||
		request.Method != http.MethodGet && request.Method != http.MethodPut {
		http.Error(w, "unsupported target request", http.StatusForbidden)
		return
	}
	cluster, path, ok := strings.Cut(strings.TrimPrefix(request.URL.Path, prefix), "/")
	generation, err := strconv.ParseInt(request.Header.Get("X-AegisOps-Claim-Generation"), 10, 64)
	if !ok || !workloadidentity.Identifier(cluster) || err != nil || generation <= 0 {
		http.Error(w, "invalid execution binding", http.StatusForbidden)
		return
	}
	binding := Binding{ClusterID: cluster, Generation: generation, LeaseID: request.Header.Get("X-AegisOps-Lease-ID"),
		ExecutionID: request.Header.Get("X-AegisOps-Execution-ID"), SpecDigest: request.Header.Get("X-AegisOps-Spec-Digest"),
		PermitID: request.Header.Get("X-AegisOps-Permit-ID"), DispatchID: request.Header.Get("X-AegisOps-Dispatch-ID")}
	if raw := request.Header.Get("X-AegisOps-Request-Set-Version"); raw != "" {
		version, err := strconv.Atoi(raw)
		if err != nil || version < 1 {
			http.Error(w, "invalid request set binding", http.StatusForbidden)
			return
		}
		binding.RequestSetVersion = version
	}
	forward := request.Clone(request.Context())
	forward.URL.Path = "/" + path
	if request.Header.Get("X-AegisOps-Observe-Exec") != "" {
		if request.Header.Get("X-AegisOps-Observe-Exec") != "1" {
			http.Error(w, "invalid observation request", 403)
			return
		}
		r.serveExecObservation(w, forward, binding)
		return
	}
	if forward.Method == http.MethodPut && binding.PermitID == "" {
		http.Error(w, "missing dispatch binding", http.StatusForbidden)
		return
	}
	initial := forward
	if forward.Method == http.MethodPut {
		// Credential resolution requires read access to the same object.
		// This request only checks authority. Authorize still validates and
		// admits the original PUT before forwarding it.
		initial = forward.Clone(forward.Context())
		initial.Method = http.MethodGet
		initial.Body = http.NoBody
		initial.ContentLength = 0
		initial.TransferEncoding = nil
	}
	target, err := r.Resolve(initial.Context(), binding, initial)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			http.Error(w, "target authority unavailable", http.StatusServiceUnavailable)
		} else {
			http.Error(w, "target access denied", http.StatusForbidden)
		}
		return
	}
	k8sgateway.ServeBoundResource(w, forward, target)
}
