package controlapi

import (
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"net/http"
	"strings"
)

type Identity = workloadidentity.Identity
type CertificateActive = workloadidentity.CertificateActive

var errUnauthenticated = workloadidentity.ErrUnauthenticated
var errWrongAudience = workloadidentity.ErrWrongAudience

func (h *Handler) identity(r *http.Request) (Identity, error) {
	authority := workloadidentity.Authenticator{Roots: h.ca, CurrentRoots: h.currentCAs, Domain: h.domain, Audience: "api", Active: h.active}
	id, err := authority.Authenticate(r.Context(), r.TLS)
	// The API is also the certificate issuer for Gateway identities.
	// Only renewal may authenticate that audience, never execution endpoints.
	path := r.URL.Path
	prefix, suffix := "/internal/v1/workloads/", "/certificates/renew"
	if errors.Is(err, errWrongAudience) && r.Method == http.MethodPost && r.URL.RawQuery == "" &&
		r.URL.EscapedPath() == path && strings.HasPrefix(path, prefix) && strings.HasSuffix(path, suffix) &&
		token(strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)) {
		authority.Audience = "gateway"
		return authority.Authenticate(r.Context(), r.TLS)
	}
	return id, err
}
func executorFor(role string) string {
	switch role {
	case "tool-executor":
		return "cluster_tool"
	case "runner":
		return "sandbox"
	case "host-adapter":
		return "host"
	}
	return ""
}
func token(value string) bool { return workloadidentity.Identifier(value) }
