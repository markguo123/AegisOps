package executionworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// FreezeChatExecution converts only server-prepared targets supported by
// the Worker. It never infers a target from the approval request body.
func FreezeChatExecution(ctx context.Context, spec store.ExecutionSpec, preview string) (*store.ExecutionSpec, error) {
	scale, hasScale := executor.PreparedDeploymentScale(ctx, spec.Target)
	req, uid, containerID, hasPod := executor.PreparedPodExecBinding(ctx, spec.ActorID, spec.SessionID)
	if !hasScale && !hasPod {
		return nil, nil
	}
	if hasPod && !hasScale {
		return freezePreparedPodExec(spec, preview, req, uid, containerID)
	}
	return freezePreparedScale(ctx, spec, preview, scale)
}

func freezePreparedScale(ctx context.Context, spec store.ExecutionSpec, preview string, scale executor.DeploymentScaleBinding) (*store.ExecutionSpec, error) {
	if !executor.PreparedScaleMatchesCommand(ctx, preview) {
		return nil, errors.New("prepared Deployment scale does not match the approval preview")
	}
	spec.ToolName = "scale_deployment"
	target := clusterObjectTarget{ClusterID: spec.Target, Namespace: scale.Namespace, Kind: "Deployment", Group: "apps",
		Resource: "deployments", Name: scale.Name, UID: scale.UID, ResourceVersion: scale.ResourceVersion}
	return freezeChatSpec(spec, target, struct{ Replicas int32 }{scale.Replicas}, func(spec store.ExecutionSpec) error {
		_, _, err := clusterObjectSpec(spec)
		return err
	})
}

func freezePreparedPodExec(spec store.ExecutionSpec, preview string, req cmdplan.PodExecRequest, uid, containerID string) (*store.ExecutionSpec, error) {
	if preview != cmdplan.KubectlExecCommand(req) {
		return nil, errors.New("prepared container execution does not match the approval preview")
	}
	spec.ToolName = KubectlToolName
	target := podExecTarget{
		ClusterID: spec.Target, Namespace: req.Namespace, Kind: "Pod", Resource: "pods",
		Name: req.Pod, UID: uid, PodUID: uid, Container: req.Container, ContainerID: containerID,
		ArgvDigest: cmdplan.ArgvDigest(req.Argv),
	}
	return freezeChatSpec(spec, target, struct{ Command string }{preview}, func(spec store.ExecutionSpec) error {
		_, err := podExecSpec(spec)
		return err
	})
}

func freezeChatSpec(spec store.ExecutionSpec, target, args any, validate func(store.ExecutionSpec) error) (*store.ExecutionSpec, error) {
	if spec.ExecutionID == "" || spec.SessionID == "" || spec.ActorID == "" || spec.ToolCallID == "" ||
		spec.ApprovalID == "" || spec.CredentialVersion == "" {
		return nil, errors.New("incomplete prepared chat execution")
	}
	if spec.ToolVersion == "" {
		spec.ToolVersion = "1"
	}
	spec.ExecutorType = "cluster_tool"
	spec.OriginType, spec.OriginID = "session", spec.SessionID
	spec.ApprovalKind = "human"
	spec.IdentityRef, spec.OutputPolicy, spec.ContentRefs = "{}", "{}", "[]"
	targetJSON, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	spec.Target, spec.Arguments = string(targetJSON), string(argsJSON)
	if err := validate(spec); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(payload)
	spec.SpecDigest = hex.EncodeToString(digest[:])
	return &spec, nil
}
