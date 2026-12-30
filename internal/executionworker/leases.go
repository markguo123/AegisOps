package executionworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// ClusterLeaseConstraints is constructed only from the frozen, versioned tool
// specification. Gateway must match these constraints on each target request.
type ClusterLeaseConstraints struct {
	SecretRead        *secretread.Target    `json:"secretRead,omitempty"`
	Operation         *operationplan.Target `json:"operation,omitempty"`
	ScanRead          *scanread.Target      `json:"scanRead,omitempty"`
	StructuredRead    *ResourceReadTarget   `json:"structuredRead,omitempty"`
	ActorID           string                `json:"actorId"`
	WorkerID          string                `json:"workerId"`
	ClaimGeneration   int64                 `json:"claimGeneration"`
	SpecDigest        string                `json:"specDigest"`
	CredentialVersion string                `json:"credentialVersion"`
	Group             string                `json:"group"`
	Resource          string                `json:"resource"`
	InvolvedUID       string                `json:"involvedUid,omitempty"`
	Subresource       string                `json:"subresource,omitempty"`
	Verbs             []string              `json:"verbs"`
	Namespace         string                `json:"namespace"`
	Name              string                `json:"name"`
	UID               string                `json:"uid,omitempty"`
	ResourceVersion   string                `json:"resourceVersion,omitempty"`
	Replicas          *int32                `json:"replicas,omitempty"`
	// pods/exec binding: the target Pod UID, resolved container and full argv
	// digest are frozen here. The live container instance is verified by Gateway.
	PodUID            string `json:"podUid,omitempty"`
	Container         string `json:"container,omitempty"`
	ContainerID       string `json:"containerId,omitempty"`
	ArgvDigest        string `json:"argvDigest,omitempty"`
	ObserveExec       bool   `json:"observeExec,omitempty"`
	ExecVerb          string `json:"execVerb,omitempty"`
	IsolationSnapshot string `json:"isolationSnapshot,omitempty"`
	// 受控只读 kubectl（v3）：有限请求集随同一租约冻结，Gateway 逐请求复核。
	RequestSetVersion int               `json:"requestSetVersion,omitempty"`
	Requests          []requestset.Rule `json:"requests,omitempty"`
}

var ErrCredentialVersionChanged = errors.New("cluster credential version changed")

type ClusterLeaseResolver struct {
	Store       store.TargetAccessLeaseStore
	Authorizer  ClusterAuthorizer
	Credentials CredentialVersionSource
}
type CredentialVersionSource interface {
	ExecutionVersion(context.Context, string) (string, error)
}

// Resolve plugs into StoreStartReviewSource.ResolveTargetLease. It reuses the
// existing tool decoder and platform Authorizer before issuing the lease.
func (r ClusterLeaseResolver) Resolve(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	if claim.Recovery || claim.ExecutionID != claim.Fence.ExecutionID || claim.SpecDigest == "" || claim.CredentialVersion == "" {
		return "", errUnsupportedClusterSpec
	}
	if r.Store == nil || r.Authorizer == nil || r.Credentials == nil {
		return "", errors.New("cluster lease authority unavailable")
	}
	if secretread.Name(claim.ToolName) {
		return r.resolveSecretRead(ctx, claim)
	}
	if operationName(claim.ToolName, claim.ToolVersion) {
		return r.resolveOperation(ctx, claim)
	}
	if claim.ExecutionSpec.ToolName == KubectlToolName {
		if claim.ExecutionSpec.ToolVersion == KubectlReadVersion {
			return r.resolveKubectlRead(ctx, claim)
		}
		return r.resolvePodExec(ctx, claim)
	}
	if claim.ToolName == PodExecObserveTool {
		return r.resolvePodObserve(ctx, claim)
	}
	if isResourceRead(claim.ToolName) {
		return r.resolveResourceRead(ctx, claim)
	}
	if scanread.Name(claim.ToolName) {
		return r.resolveScanRead(ctx, claim)
	}
	if operationName(claim.ToolName, claim.ToolVersion) {
		return r.resolveOperation(ctx, claim)
	}
	target, replicas, err := clusterObjectSpec(claim.ExecutionSpec)
	if err != nil {
		return "", errUnsupportedClusterSpec
	}
	version, err := r.Credentials.ExecutionVersion(ctx, target.ClusterID)
	if err != nil {
		return "", err
	}
	if version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	actions := []string{authz.ActionRead}
	if replicas != nil {
		actions = append(actions, authz.ActionOperate)
	}
	if err := r.Authorizer.Authorize(ctx, claim.ActorID, authz.Target{ClusterID: target.ClusterID, Namespace: target.Namespace, Resource: target.Group + "/" + target.Resource, Name: target.Name, Actions: actions}); err != nil {
		return "", err
	}
	if target.InvolvedUID == "" {
		target.InvolvedUID = target.EventQuery.UID
	}
	constraints := ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: claim.CredentialVersion, Group: target.Group, Resource: target.Resource, Namespace: target.Namespace, Name: target.Name, InvolvedUID: target.InvolvedUID, UID: target.UID, ResourceVersion: target.ResourceVersion, Replicas: replicas}
	constraints.Verbs = []string{"get"}
	if claim.ToolName == "get_pods" || claim.ToolName == "get_events" {
		constraints.Verbs = []string{"list"}
	}
	if replicas != nil {
		constraints.Verbs = append(constraints.Verbs, "update")
	}
	return r.createLease(ctx, claim, target.ClusterID, constraints)
}

// resolvePodExec mints a create/pods/exec lease bound to the frozen Pod UID,
// resolved container and argv digest. It is the only lease shape that carries a
// subresource; every other target keeps an empty subresource.
func (r ClusterLeaseResolver) resolvePodExec(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	target, err := podExecSpec(claim.ExecutionSpec)
	if err != nil {
		return "", err
	}
	version, err := r.Credentials.ExecutionVersion(ctx, target.ClusterID)
	if err != nil {
		return "", err
	}
	if version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if err := r.Authorizer.Authorize(ctx, claim.ActorID, authz.Target{ClusterID: target.ClusterID, Namespace: target.Namespace, Resource: "/pods", Name: target.Name, Subresource: "exec", Actions: []string{authz.ActionOperate}}); err != nil {
		return "", err
	}
	constraints := ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: claim.CredentialVersion, Group: target.Group, Resource: target.Resource, Subresource: "exec", Verbs: []string{"create", "get"}, Namespace: target.Namespace, Name: target.Name, UID: target.UID, PodUID: target.PodUID, Container: target.Container, ContainerID: target.ContainerID, ArgvDigest: target.ArgvDigest}
	if claim.ToolVersion == "2" {
		constraints.Verbs = []string{target.ExecVerb}
		constraints.IsolationSnapshot = target.IsolationSnapshot
	}
	return r.createLease(ctx, claim, target.ClusterID, constraints)
}

func (r ClusterLeaseResolver) createLease(ctx context.Context, claim store.CanonicalExecutionClaim, clusterID string, constraints ClusterLeaseConstraints) (string, error) {
	encoded, err := json.Marshal(constraints)
	if err != nil {
		return "", err
	}
	until := minTime(claim.LeaseUntil, time.Now().UTC().Add(120*time.Second)).Truncate(time.Millisecond)
	lease := store.TargetAccessLease{LeaseID: rand.Text(), ExecutionID: claim.ExecutionID, ClusterID: clusterID, Constraints: string(encoded), ExpiresAt: until}
	if err := r.Store.CreateTargetAccessLease(ctx, claim.Fence, lease); err != nil {
		return "", err
	}
	return lease.LeaseID, nil
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
