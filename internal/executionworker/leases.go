package executionworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// ClusterLeaseConstraints is constructed only from the frozen, versioned tool
// specification. Gateway must match these constraints on each target request.
type ClusterLeaseConstraints struct {
	ActorID           string   `json:"actorId"`
	WorkerID          string   `json:"workerId"`
	ClaimGeneration   int64    `json:"claimGeneration"`
	SpecDigest        string   `json:"specDigest"`
	CredentialVersion string   `json:"credentialVersion"`
	Group             string   `json:"group"`
	Resource          string   `json:"resource"`
	Verbs             []string `json:"verbs"`
	Namespace         string   `json:"namespace"`
	Name              string   `json:"name"`
	UID               string   `json:"uid,omitempty"`
	ResourceVersion   string   `json:"resourceVersion,omitempty"`
	Replicas          *int32   `json:"replicas,omitempty"`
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
	target, replicas, err := deploymentSpec(claim.ExecutionSpec)
	if err != nil || claim.Recovery || claim.ExecutionID != claim.Fence.ExecutionID || claim.SpecDigest == "" || claim.CredentialVersion == "" {
		return "", errUnsupportedClusterSpec
	}
	if r.Store == nil || r.Authorizer == nil || r.Credentials == nil {
		return "", errors.New("cluster lease authority unavailable")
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
	if err := r.Authorizer.Authorize(ctx, claim.ActorID, authz.Target{ClusterID: target.ClusterID, Namespace: target.Namespace, Resource: "apps/deployments", Name: target.Name, Actions: actions}); err != nil {
		return "", err
	}
	constraints := ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: claim.CredentialVersion, Group: target.Group, Resource: target.Resource, Namespace: target.Namespace, Name: target.Name, UID: target.UID, ResourceVersion: target.ResourceVersion, Replicas: replicas}
	constraints.Verbs = []string{"get"}
	if replicas != nil {
		constraints.Verbs = append(constraints.Verbs, "update")
	}
	encoded, err := json.Marshal(constraints)
	if err != nil {
		return "", err
	}
	until := minTime(claim.LeaseUntil, time.Now().UTC().Add(120*time.Second)).Truncate(time.Millisecond)
	lease := store.TargetAccessLease{LeaseID: rand.Text(), ExecutionID: claim.ExecutionID, ClusterID: target.ClusterID, Constraints: string(encoded), ExpiresAt: until}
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
