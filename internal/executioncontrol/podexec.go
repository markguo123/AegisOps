package executioncontrol

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"time"
)

// PrepareRunPodExec uses only API-owned observations and credential versions.
func (s *Service) PrepareRunPodExec(ctx context.Context, spec store.ExecutionSpec, command cmdplan.PodExecRequest, observationID ...string) (*store.ExecutionSpec, string, error) {
	if len(observationID) != 1 || observationID[0] == "" || s.Store == nil || s.Versions == nil || spec.RunID == "" {
		return nil, "", ErrAccessDenied
	}
	source, ok := s.Store.(store.GatewayObservationStore)
	if !ok {
		return nil, "", ErrAccessDenied
	}
	fact, err := source.GetGatewayObservation(ctx, observationID[0])
	if err != nil || fact.Failure != "" || !fact.RBACAllowed || !fact.ExpiresAt.After(time.Now()) || fact.PodUID == "" || fact.Container == "" || fact.ContainerID == "" || fact.IsolationSnapshot == "" || fact.Verb != "create" {
		return nil, "", ErrAccessDenied
	}
	observed, err := s.Store.GetCanonicalExecution(ctx, fact.ExecutionID)
	if err != nil || observed.RunID != spec.RunID || observed.SessionID != spec.SessionID || observed.ActorID != spec.ActorID || observed.SpecDigest != fact.SpecDigest || observed.Fence.Generation != fact.Generation || observed.CredentialVersion != spec.CredentialVersion {
		return nil, "", ErrAccessDenied
	}
	state, err := s.Store.GetExecutionStartState(ctx, fact.ExecutionID)
	if err != nil || state.Status != "succeeded" {
		return nil, "", ErrAccessDenied
	}
	target, err := executionworker.PodExecObserveSpec(observed.ExecutionSpec)
	if err != nil || target.ClusterID != spec.Target || target.Namespace != command.Namespace || target.Name != command.Pod || target.ToolCallID != spec.ToolCallID || target.ArgvDigest != cmdplan.ArgvDigest(command.Argv) || target.Container != command.Container || target.Verb != fact.Verb || fact.CredentialVersion != spec.CredentialVersion {
		return nil, "", ErrAccessDenied
	}
	version, err := s.Versions.ExecutionVersion(ctx, spec.Target)
	if err != nil || version != spec.CredentialVersion || !s.ValidPodExecCommand(command) {
		return nil, "", ErrAccessDenied
	}
	return executionworker.FreezeObservedPodExec(spec, command, *fact)
}

func (s *Service) ValidPodExecCommand(command cmdplan.PodExecRequest) bool {
	preview := cmdplan.KubectlExecCommand(command)
	args, _ := json.Marshal(struct{ Command string }{preview})
	return len(preview) <= 8192 && store.RedactJSONPayload(string(args)) == string(args) && !approval.IsDenied(s.PodExecDenyOps, preview)
}

func (s *Service) RecordPodExecObservation(ctx context.Context, gateway string, fact model.PodExecObservation) error {
	claim, err := s.Store.GetCanonicalExecution(ctx, fact.ExecutionID)
	if err != nil {
		return err
	}
	target, err := executionworker.PodExecObserveSpec(claim.ExecutionSpec)
	if err != nil || fact.Generation != claim.Fence.Generation || fact.SpecDigest != claim.SpecDigest || fact.CredentialVersion != claim.CredentialVersion || fact.Verb != target.Verb || (fact.Failure == "" && (!fact.RBACAllowed || fact.PodUID == "" || fact.Container == "" || fact.ContainerID == "" || fact.IsolationSnapshot == "" || target.Container != "" && target.Container != fact.Container)) {
		return ErrAccessDenied
	}
	_, err = s.AuthorizeTarget(ctx, fact.LeaseID, TargetRequest{ExecutionID: fact.ExecutionID, Generation: fact.Generation, SpecDigest: fact.SpecDigest, ClusterID: target.ClusterID, Resource: "pods", Namespace: target.Namespace, Name: target.Name, Verb: "get"})
	if err != nil {
		return err
	}
	source, ok := s.Store.(store.GatewayObservationStore)
	if !ok {
		return ErrAccessDenied
	}
	return source.RecordGatewayObservation(ctx, claim.Fence, gateway, fact)
}
