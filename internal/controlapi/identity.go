package controlapi

import (
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"net/http"
)

type Identity = workloadidentity.Identity
type CertificateActive = workloadidentity.CertificateActive

var errUnauthenticated = workloadidentity.ErrUnauthenticated
var errWrongAudience = workloadidentity.ErrWrongAudience

func (h *Handler) identity(r *http.Request) (Identity, error) {
	authority := workloadidentity.Authenticator{Roots: h.ca, CurrentRoots: h.currentCAs, Domain: h.domain, Audience: "api", Active: h.active}
	return authority.Authenticate(r.Context(), r.TLS)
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
