package executioncontrol

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"reflect"
	"time"
)

func (s *Service) authorizeSecretRead(ctx context.Context, c *store.CanonicalExecutionClaim, l *store.TargetAccessLease, b executionworker.ClusterLeaseConstraints, r TargetRequest) (*TargetDecision, error) {
	t, e := executionworker.DecodeSecretRead(c.ExecutionSpec)
	if e != nil || !reflect.DeepEqual(t, *b.SecretRead) || r.Method != "GET" || r.Operation || r.ScanRead || r.StructuredRead || r.RequestSetVersion != 0 || b.ActorID != c.ActorID || b.WorkerID != c.Fence.WorkerID || b.SpecDigest != c.SpecDigest || b.ClaimGeneration != c.Fence.Generation || b.CredentialVersion != c.CredentialVersion {
		return nil, ErrAccessDenied
	}
	target, e := t.Check(r.Path)
	if e != nil {
		return nil, ErrAccessDenied
	}
	if e = s.checkAccess(ctx, c); e != nil {
		return nil, e
	}
	if e = s.Checker.Authorizer.Authorize(ctx, c.ActorID, target); e != nil {
		return nil, accessError(e)
	}
	d := &TargetDecision{LeaseID: l.LeaseID, ExpiresAt: l.ExpiresAt, Constraints: b}
	if c.LeaseUntil.Before(d.ExpiresAt) {
		d.ExpiresAt = c.LeaseUntil
	}
	if !d.ExpiresAt.After(time.Now()) {
		return nil, ErrAccessDenied
	}
	if !t.Info {
		if !secretread.Enabled(s.SecretAccess) {
			return nil, ErrAccessDenied
		}
		source, ok := s.Store.(store.SecretConsumerStore)
		if !ok {
			return nil, ErrAccessDenied
		}
		d.SecretConsumer, e = source.GetSecretConsumer(ctx, c.ExecutionID)
		if e != nil {
			return nil, e
		}
	}
	return d, nil
}
func (s *Service) RecordSecretDelivery(ctx context.Context, gateway string, f model.PodExecObservation) error {
	c, e := s.Store.GetCanonicalExecution(ctx, f.ExecutionID)
	if e != nil {
		return e
	}
	t, e := executionworker.DecodeSecretRead(c.ExecutionSpec)
	if e != nil || t.Info || f.Kind != "secret_delivery_observation" || f.SecretDelivery == nil || f.Generation != c.Fence.Generation || f.SpecDigest != c.SpecDigest || f.CredentialVersion != c.CredentialVersion {
		return ErrAccessDenied
	}
	d, e := s.AuthorizeTarget(ctx, f.LeaseID, TargetRequest{SecretRead: true, ExecutionID: f.ExecutionID, Generation: f.Generation, SpecDigest: f.SpecDigest, ClusterID: t.ClusterID, Method: "GET", Path: t.URI()})
	if e != nil {
		return e
	}
	var sealed secretread.Delivery
	if json.Unmarshal(*f.SecretDelivery, &sealed) != nil || sealed.Recipient != d.SecretConsumer.PublicKey || sealed.Ciphertext == "" || sealed.Result == nil || f.RequestID != store.ExecutionFieldDigest("secret-delivery\x00"+f.SpecDigest+"\x00"+sealed.Recipient) || len(*f.SecretDelivery) > 128<<10 {
		return ErrAccessDenied
	}
	source, ok := s.Store.(store.GatewayObservationStore)
	if !ok {
		return ErrAccessDenied
	}
	return source.RecordGatewayObservation(ctx, c.Fence, gateway, f)
}
