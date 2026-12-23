package controlapi

import (
	"context"
	"crypto/x509"
	"net/http"
	"strings"
	"time"
)

// peerServingCertificate issues the listener certificate a registered component
// needs for its own mTLS server port (V5 S1: the exec Gateway). The caller must
// already hold a valid client identity for exactly that enrollment, and it may
// only request dial names the operator allowlisted in platform.internal.names.
// Nothing in the CSR is trusted except the public key.
func (h *Handler) peerServingCertificate(w http.ResponseWriter, r *http.Request, id Identity) {
	if h.authority == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "工作负载签发服务尚未就绪")
		return
	}
	enrollmentID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/workloads/"), "/serving-certificates")
	if !token(enrollmentID) {
		fail(w, r, 400, "INVALID_ARGUMENT", "工作负载标识无效")
		return
	}
	var input struct {
		CSR   []byte   `json:"csr"`
		Names []string `json:"names"`
	}
	if !decode(w, r, &input) {
		return
	}
	if len(input.Names) == 0 || len(input.Names) > 16 {
		fail(w, r, 400, "INVALID_ARGUMENT", "监听证书必须声明 1-16 个名字")
		return
	}
	names := make([]string, 0, len(input.Names))
	seen := map[string]bool{}
	for _, name := range input.Names {
		name = strings.ToLower(strings.TrimSpace(name))
		if !token(name) || !h.serving[name] {
			fail(w, r, 403, "PERMISSION_DENIED", "监听名字不在 platform.internal.names 允许列表内")
			return
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	if len(input.CSR) == 0 || len(input.CSR) > 32<<10 {
		fail(w, r, 400, "INVALID_ARGUMENT", "监听证书请求无效")
		return
	}
	csr, err := x509.ParseCertificateRequest(input.CSR)
	if err != nil || csr.CheckSignature() != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "监听证书请求无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	issuer, err := h.authority.Issuer(ctx)
	if err != nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "工作负载签发服务暂时不可用")
		return
	}
	enrollment, err := issuer.Registry.GetWorkloadEnrollment(ctx, enrollmentID)
	if err != nil || enrollment.RevokedAt.Valid || enrollment.Principal != id.Principal {
		fail(w, r, 401, "UNAUTHENTICATED", "工作负载凭据无效或已撤销")
		return
	}
	certificate, expires, err := issuer.IssuePeerServing(enrollment.Principal, csr.PublicKey, names)
	if err != nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "监听证书签发失败")
		return
	}
	reply(w, r, 201, map[string]any{"certificatePem": string(certificate), "expiresAt": expires}, nil)
}