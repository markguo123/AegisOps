package executioncontrol

import (
	"context"
	"encoding/json"

	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func (s *Service) RecordResourceReadObservation(ctx context.Context, gateway string, fact model.PodExecObservation) error {
	claim, err := s.Store.GetCanonicalExecution(ctx, fact.ExecutionID)
	if err != nil {
		return err
	}
	target, err := executionworker.DecodeResourceRead(claim.ExecutionSpec)
	if err != nil || fact.Kind != "resource_read_observation" || fact.Generation != claim.Fence.Generation || fact.SpecDigest != claim.SpecDigest || fact.CredentialVersion != claim.CredentialVersion || fact.RequestID != store.ExecutionFieldDigest("structured-read\x00"+claim.SpecDigest) || fact.Container != "" || fact.ContainerID != "" || fact.IsolationSnapshot != "" || fact.Verb != "" || fact.RBACAllowed || fact.Failure != "" || (fact.NextPageTokenDigest != "" && len(fact.NextPageTokenDigest) != 64) {
		return ErrAccessDenied
	}
	switch target.Tool {
	case "list_resources":
		if fact.PodUID != "" || len(fact.ContainerNames) != 0 || len(fact.InitContainerNames) != 0 {
			return ErrAccessDenied
		}
	case executionworker.PodLogObserveTool:
		if fact.PodUID == "" || fact.NextPageTokenDigest != "" || len(fact.ContainerNames) == 0 || len(fact.ContainerNames) > 128 || len(fact.InitContainerNames) > 128 {
			return ErrAccessDenied
		}
	default:
		return ErrAccessDenied
	}
	if _, err := s.AuthorizeTarget(ctx, fact.LeaseID, TargetRequest{StructuredRead: true, ExecutionID: fact.ExecutionID, Generation: fact.Generation, SpecDigest: fact.SpecDigest, ClusterID: target.ClusterID, Method: "GET", Path: target.Query.URI(target.Tool)}); err != nil {
		return err
	}
	source, ok := s.Store.(store.GatewayObservationStore)
	if !ok {
		return ErrAccessDenied
	}
	if saved, err := source.GetGatewayObservation(ctx, fact.ObservationID); err == nil {
		copy := fact
		copy.ObservedAt, copy.ExpiresAt = saved.ObservedAt, saved.ExpiresAt
		a, _ := json.Marshal(copy)
		b, _ := json.Marshal(saved)
		if string(a) != string(b) {
			return store.ErrExecutionResultConflict
		}
		return nil
	}
	return source.RecordGatewayObservation(ctx, claim.Fence, gateway, fact)
}
