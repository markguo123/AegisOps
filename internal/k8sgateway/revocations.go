package k8sgateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// RevocationHandler runs on Gateway's internal mTLS listener. It never reads the
// business database. An acknowledgement is returned after transports close.
type RevocationHandler struct {
	Identity workloadidentity.Authenticator
	Streams  *StreamRegistry
	Instance string
}

func (h RevocationHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	identity, err := h.Identity.Authenticate(r.Context(), r.TLS)
	if err != nil {
		status := 503
		if errors.Is(err, workloadidentity.ErrUnauthenticated) {
			status = 401
		} else if errors.Is(err, workloadidentity.ErrWrongAudience) {
			status = 403
		}
		proxyError(w, status, "AUTHENTICATION: internal identity unavailable")
		return
	}
	if identity.Role != "api" {
		proxyError(w, 403, "SCOPE_DENIED: only API may revoke target access")
		return
	}
	if h.Streams == nil || !workloadidentity.Identifier(h.Instance) {
		proxyError(w, 503, "TOOL_UNAVAILABLE: revocation service unavailable")
		return
	}
	if r.Method != "POST" || !strings.HasPrefix(r.URL.Path, "/internal/v1/access-leases/") || !strings.HasSuffix(r.URL.Path, "/revoke") || r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path {
		proxyError(w, 404, "NOT_FOUND: revocation endpoint unavailable")
		return
	}
	leaseID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/access-leases/"), "/revoke")
	if !workloadidentity.Identifier(leaseID) || !workloadidentity.Identifier(r.Header.Get("X-Request-ID")) || !workloadidentity.Identifier(r.Header.Get("Idempotency-Key")) {
		proxyError(w, 400, "INVALID_ARGUMENT: invalid revocation identity")
		return
	}
	var input struct {
		RevocationID string `json:"revocationId"`
		ExecutionID  string `json:"executionId"`
		Reason       string `json:"reason"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !workloadidentity.Identifier(input.RevocationID) || !workloadidentity.Identifier(input.ExecutionID) || len(input.Reason) > 256 {
		proxyError(w, 400, "INVALID_ARGUMENT: invalid revocation payload")
		return
	}
	h.Streams.Revoke(leaseID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"requestId": r.Header.Get("X-Request-ID"), "data": map[string]any{"gatewayId": h.Instance, "leaseId": leaseID, "revocationId": input.RevocationID, "stoppedNewRequests": true, "activeStreamsTerminated": true, "at": time.Now().UTC()}})
}
