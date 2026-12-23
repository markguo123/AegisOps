package controlapi

import (
	"context"
	"crypto/tls"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"strings"
	"time"
)

func (h *Handler) enroll(w http.ResponseWriter, r *http.Request) {
	if h.authority == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "工作负载注册服务尚未就绪")
		return
	}
	if r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version < tls.VersionTLS12 {
		fail(w, r, 403, "PERMISSION_DENIED", "首次注册必须通过受信 HTTPS 连接")
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/workloads/"), "/certificates")
	if r.Method != "POST" || !token(id) || !token(r.Header.Get("X-Request-ID")) || !token(r.Header.Get("Idempotency-Key")) || r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path || r.Header.Get("Content-Type") != "application/json" {
		fail(w, r, 400, "INVALID_ARGUMENT", "工作负载注册请求无效")
		return
	}
	var input struct {
		BootstrapToken string `json:"bootstrapToken"`
		CSR            []byte `json:"csr"`
	}
	if !decode(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	issuer, err := h.authority.Issuer(ctx)
	if err != nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "工作负载签发服务暂时不可用")
		return
	}
	receipt, err := issuer.EnrollRequest(ctx, requestKey(r, Identity{}, input), id, input.BootstrapToken, input.CSR)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		workloadFailure(w, r, err)
		return
	}
	reply(w, r, receipt.StatusCode, map[string]any{"certificatePem": receipt.CertificatePEM}, nil)
}
func (h *Handler) renewCertificate(w http.ResponseWriter, r *http.Request, identity Identity) {
	if h.authority == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "工作负载续期服务尚未就绪")
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/workloads/"), "/certificates/renew")
	if !token(id) {
		fail(w, r, 400, "INVALID_ARGUMENT", "工作负载标识无效")
		return
	}
	var input struct {
		CSR []byte `json:"csr"`
	}
	if !decode(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	issuer, err := h.authority.Issuer(ctx)
	if err != nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "工作负载签发服务暂时不可用")
		return
	}
	receipt, err := issuer.RenewRequest(r.WithContext(ctx), requestKey(r, identity, input), id, input.CSR)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		workloadFailure(w, r, err)
		return
	}
	reply(w, r, receipt.StatusCode, map[string]any{"certificatePem": receipt.CertificatePEM}, nil)
}
func workloadFailure(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errUnauthenticated), errors.Is(err, store.ErrNotFound):
		fail(w, r, 401, "UNAUTHENTICATED", "工作负载凭据无效或已撤销")
	case errors.Is(err, store.ErrWorkloadIdentityConflict):
		fail(w, r, 409, "REVISION_CONFLICT", "注册状态已经改变，请核对原请求")
	default:
		storeFailure(w, r, err)
	}
}
