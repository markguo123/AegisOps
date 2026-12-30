package gatewayresolver

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// ServeHTTP exposes the Resolver on the Access Gateway listener without
// granting a general Kubernetes proxy or forwarding caller credentials.
func (r Resolver) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/gateway/v1/secret-reveal" {
		r.serveSecretReveal(w, request)
		return
	}
	const prefix = "/gateway/v1/clusters/"
	if request.URL.IsAbs() || request.URL.EscapedPath() != request.URL.Path ||
		request.URL.ForceQuery || request.Header.Get("Upgrade") != "" ||
		!strings.HasPrefix(request.URL.Path, prefix) ||
		request.Method != http.MethodGet && request.Method != http.MethodPut && !(request.Header.Get("X-AegisOps-Operation") == "1" && (request.Method == http.MethodPatch || request.Method == http.MethodDelete || request.Method == http.MethodPost)) {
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
	if raw := request.Header.Get("X-AegisOps-Secret-Read"); raw != "" {
		if raw != "1" || request.Method != "GET" || request.Header.Get("X-AegisOps-Operation") != "" || request.Header.Get("X-AegisOps-Scan-Read") != "" || request.Header.Get("X-AegisOps-Structured-Read") != "" || request.Header.Get("X-AegisOps-Request-Set-Version") != "" || request.Header.Get("X-AegisOps-Observe-Exec") != "" {
			http.Error(w, "invalid Secret binding", 403)
			return
		}
		binding.SecretRead = true
	}
	if raw := request.Header.Get("X-AegisOps-Operation"); raw != "" {
		if raw != "1" || request.Header.Get("X-AegisOps-Observe-Exec") != "" || request.Header.Get("X-AegisOps-Scan-Read") != "" || request.Header.Get("X-AegisOps-Structured-Read") != "" || request.Header.Get("X-AegisOps-Request-Set-Version") != "" {
			http.Error(w, "invalid operation binding", 403)
			return
		}
		binding.Operation = true
		binding.Ordinal = -1
		if ordinal := request.Header.Get("X-AegisOps-Operation-Ordinal"); ordinal != "" {
			binding.Ordinal, err = strconv.Atoi(ordinal)
			if err != nil || binding.Ordinal < 0 {
				http.Error(w, "invalid operation ordinal", 403)
				return
			}
		}
	}
	if raw := request.Header.Get("X-AegisOps-Scan-Read"); raw != "" {
		if raw != "1" || request.Header.Get("X-AegisOps-Observe-Exec") != "" || request.Header.Get("X-AegisOps-Structured-Read") != "" || request.Header.Get("X-AegisOps-Request-Set-Version") != "" {
			http.Error(w, "invalid scan binding", 403)
			return
		}
		binding.ScanRead = true
	}
	if raw := request.Header.Get("X-AegisOps-Structured-Read"); raw != "" {
		if raw != "1" {
			http.Error(w, "invalid structured read", 403)
			return
		}
		binding.StructuredRead = true
	}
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
	if binding.SecretRead {
		r.serveSecretRead(w, forward, binding)
		return
	}
	if request.Header.Get("X-AegisOps-Observe-Exec") != "" {
		if request.Header.Get("X-AegisOps-Observe-Exec") != "1" {
			http.Error(w, "invalid observation request", 403)
			return
		}
		r.serveExecObservation(w, forward, binding)
		return
	}
	if (forward.Method == http.MethodPut || binding.Operation && forward.Method != "GET") && binding.PermitID == "" {
		http.Error(w, "missing dispatch binding", http.StatusForbidden)
		return
	}
	initial := forward
	if forward.Method == http.MethodPut && !binding.Operation {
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
		if errors.Is(err, store.ErrSecretConsumerNotReady) {
			http.Error(w, "waiting for create input", 425)
		} else if errors.Is(err, ErrUnavailable) {
			http.Error(w, "target authority unavailable", http.StatusServiceUnavailable)
		} else {
			http.Error(w, "target access denied", http.StatusForbidden)
		}
		return
	}
	if binding.Operation && forward.Method == "GET" && forward.URL.RequestURI() == "/_create_input" {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(204)
		return
	}
	if binding.StructuredRead || binding.ScanRead || binding.Operation {
		r.serveStructuredResource(w, forward, target)
		return
	}
	k8sgateway.ServeBoundResource(w, forward, target)
}
