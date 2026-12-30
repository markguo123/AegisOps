package controlapi

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"strings"
	"time"
)

func (h *Handler) authorizeSecretReveal(w http.ResponseWriter, r *http.Request, id Identity) {
	ticketID := strings.TrimPrefix(r.URL.Path, "/internal/v1/gateway/reveals/")
	var input struct {
		Recheck bool `json:"recheck"`
	}
	if !token(ticketID) || !decode(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	source, ok := h.control.Store.(store.SecretRevealStore)
	if !ok || h.runtime == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "显示通道未就绪")
		return
	}
	t, e := source.ReadSecretReveal(ctx, ticketID)
	if e != nil {
		runtimeFailure(w, r, e)
		return
	}
	db, ok := h.runtime.Store.(store.Store)
	if !ok {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "身份服务未就绪")
		return
	}
	user, role, e := auth.New(db.Users(), db.Roles()).RecheckSessionHash(ctx, t.SessionHash)
	if e != nil || user == nil || role == nil || user.ID != t.ActorID {
		fail(w, r, 403, "PERMISSION_DENIED", "显示授权已失效")
		return
	}
	sess, e := db.Sessions().Get(ctx, t.SessionID)
	var coverage authz.Coverage
	access, ae := h.runtime.Authorizer.EffectiveAccess(ctx, t.ActorID, t.ClusterID)
	target := authz.Target{ClusterID: t.ClusterID, Namespace: t.Namespace, Resource: "/secrets", Name: t.Name, Actions: []string{authz.ActionSecretRead}}
	if e != nil || ae != nil || sess.UserID != t.ActorID || sess.Cluster != t.ClusterID || sess.Namespace != "" && sess.Namespace != t.Namespace || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) || coverage.Limit(access).Check(target) != nil {
		fail(w, r, 403, "PERMISSION_DENIED", "显示范围已失效")
		return
	}
	version, e := h.control.Versions.ExecutionVersion(ctx, t.ClusterID)
	if e != nil || version != t.CredentialVersion {
		fail(w, r, 403, "PERMISSION_DENIED", "集群凭据已变化")
		return
	}
	if e = source.AdmitSecretReveal(ctx, ticketID, holderID(id), input.Recheck); e != nil {
		runtimeFailure(w, r, e)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, r, 200, t, nil)
}
