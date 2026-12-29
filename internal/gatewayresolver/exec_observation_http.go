package gatewayresolver

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"net/http"
	"time"
)

func (r Resolver) serveExecObservation(w http.ResponseWriter, request *http.Request, b Binding) {
	ctx, cancel := context.WithTimeout(request.Context(), 10*time.Second)
	defer cancel()
	request = request.WithContext(ctx)
	w.Header().Set("Cache-Control", "no-store")
	id := request.Header.Get("X-Request-ID")
	if request.Method != http.MethodGet || request.URL.RawQuery != "" || request.Header.Get("Upgrade") != "" || !workloadidentity.Identifier(id) || r.Credentials == nil || r.Identity.Audience != "gateway" {
		http.Error(w, "invalid observation request", 403)
		return
	}
	identity, err := r.Identity.Authenticate(request.Context(), request.TLS)
	if err != nil || identity.Role != "tool-executor" {
		http.Error(w, "observation access denied", 403)
		return
	}
	decision, err := r.authorize(request.Context(), b, request)
	if err != nil || !decision.Constraints.ObserveExec || decision.Constraints.WorkerID != holderFor(identity) {
		http.Error(w, "observation access denied", 403)
		return
	}
	c := decision.Constraints
	data, version, err := r.Credentials.ExecutionConfig(request.Context(), b.ClusterID)
	if err != nil {
		http.Error(w, "observation unavailable", 503)
		return
	}
	defer clear(data)
	if version != c.CredentialVersion {
		http.Error(w, "credential changed", 403)
		return
	}
	config, err := readTargetConfig(data)
	if err != nil {
		http.Error(w, "observation unavailable", 503)
		return
	}
	fact := model.PodExecObservation{Kind: "pod_exec_observation", RequestID: id, ObservationID: model.PodExecObservationID(b.ExecutionID, b.Generation, id), ExecutionID: b.ExecutionID, Generation: b.Generation, LeaseID: b.LeaseID, SpecDigest: b.SpecDigest, CredentialVersion: version, Verb: c.ExecVerb, ObservedAt: time.Now().UTC(), ExpiresAt: decision.ExpiresAt}
	if block, _ := pem.Decode(config.TLSClientConfig.CertData); block != nil {
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			http.Error(w, "invalid target certificate", 403)
			return
		}
		if cert.NotAfter.Before(fact.ExpiresAt) {
			fact.ExpiresAt = cert.NotAfter
		}
	}
	if !fact.ExpiresAt.After(time.Now()) {
		http.Error(w, "target credential expired", 403)
		return
	}
	observed, observeErr := (ClientPodReader{}).ObserveExec(request.Context(), config, c.Namespace, c.Name, c.Container, c.ExecVerb)
	if observeErr != nil {
		fact.Failure = "observation_denied"
	} else {
		fact.PodUID = observed.PodUID
		fact.Container = observed.Container
		fact.ContainerID = observed.ContainerID
		fact.IsolationSnapshot = observed.IsolationSnapshot
		fact.RBACAllowed = true
	}
	// Recheck after target I/O. A rotation/revocation during observation cannot
	// produce a trusted approval fact.
	current, err := r.Credentials.ExecutionVersion(request.Context(), b.ClusterID)
	if err != nil || current != version {
		http.Error(w, "credential changed", 403)
		return
	}
	if _, err = r.Identity.Authenticate(request.Context(), request.TLS); err != nil {
		http.Error(w, "identity changed", 403)
		return
	}
	latest, err := r.authorize(request.Context(), b, request)
	if err != nil || !latest.Constraints.ObserveExec || latest.Constraints.WorkerID != holderFor(identity) || latest.Constraints.CredentialVersion != version {
		http.Error(w, "observation access denied", 403)
		return
	}
	if latest.ExpiresAt.Before(fact.ExpiresAt) {
		fact.ExpiresAt = latest.ExpiresAt
	}
	if err = r.Authority.RecordObservation(request.Context(), fact); err != nil {
		http.Error(w, "observation receipt unavailable", 503)
		return
	}
	if observeErr != nil {
		http.Error(w, "observation denied", 403)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		ObservationID string `json:"observationId"`
	}{fact.ObservationID})
}
