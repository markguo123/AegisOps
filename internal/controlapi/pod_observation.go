package controlapi

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"time"
)

func (h *Handler) recordPodObservation(w http.ResponseWriter, r *http.Request, identity Identity) {
	if h.control == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "观察服务尚未就绪")
		return
	}
	var fact model.PodExecObservation
	if !decode(w, r, &fact) {
		return
	}
	if (fact.Kind != "pod_exec_observation" && fact.Kind != "resource_read_observation" && fact.Kind != "secret_delivery_observation") || !token(fact.RequestID) || fact.RequestID != r.Header.Get("X-Request-ID") || !token(fact.ExecutionID) || !token(fact.LeaseID) || fact.Generation <= 0 || fact.SpecDigest == "" || fact.ObservationID != store.GatewayObservationID(fact.ExecutionID, fact.Generation, fact.RequestID) || (fact.Failure != "" && fact.Failure != "observation_denied") {
		fail(w, r, 400, "INVALID_ARGUMENT", "观察绑定无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var recordErr error
	if fact.Kind == "secret_delivery_observation" {
		recordErr = h.control.RecordSecretDelivery(ctx, holderID(identity), fact)
	} else if fact.Kind == "resource_read_observation" {
		recordErr = h.control.RecordResourceReadObservation(ctx, holderID(identity), fact)
	} else {
		recordErr = h.control.RecordPodExecObservation(ctx, holderID(identity), fact)
	}
	if err := recordErr; err != nil {
		runtimeFailure(w, r, err)
		return
	}
	reply(w, r, 200, &executioncontrol.TargetDecision{LeaseID: fact.LeaseID, ExpiresAt: fact.ExpiresAt}, nil)
}
