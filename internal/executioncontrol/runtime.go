package executioncontrol

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"time"
)

type RuntimeStore interface {
	store.RuntimeAPIStore
	store.TaskRunStore
	Users() store.UserStore
	Sessions() store.SessionStore
}
type RuntimeService struct {
	Store      RuntimeStore
	Authorizer *authz.Service
}

func (s *RuntimeService) Authorize(ctx context.Context, fence store.RunFence) (*store.RunClaim, error) {
	if s == nil || s.Store == nil || s.Authorizer == nil {
		return nil, ErrAccessDenied
	}
	run, err := s.Store.GetRunSnapshot(ctx, fence.RunID)
	if err != nil {
		return nil, err
	}
	if run.Fence != fence || !run.LeaseUntil.After(time.Now()) || (run.Status != "claimed" && run.Status != "running") {
		return nil, store.ErrRunClaimConflict
	}
	var owner string
	var targets []store.TaskTarget
	if run.TaskID != "" {
		task, err := s.Store.GetTask(ctx, run.TaskID)
		if err != nil {
			return nil, err
		}
		if task.Status == "canceled" || task.Status == "canceling" {
			return nil, ErrAccessDenied
		}
		owner = task.OwnerID
		targets = task.Targets
	} else {
		session, err := s.Store.Sessions().Get(ctx, run.SessionID)
		if err != nil {
			return nil, err
		}
		owner = session.UserID
		if session.Cluster != "" {
			if run.TurnID != "" {
				var coverage authz.Coverage
				active, err := s.Authorizer.EffectiveAccess(ctx, owner, session.Cluster)
				if err != nil || json.Unmarshal(session.Coverage, &coverage) != nil || !coverage.CoveredBy(active) {
					return nil, ErrAccessDenied
				}
			}
			// Frozen coverage can authorize namespaced chat without cluster scope.
			if run.TurnID == "" || session.Namespace != "" {
				targets = []store.TaskTarget{{TargetType: "cluster", TargetID: session.Cluster, Namespace: session.Namespace}}
			}
		}
	}
	actor, err := s.Store.Users().Get(ctx, owner)
	if err != nil {
		return nil, err
	}
	if actor.Status != "active" {
		return nil, ErrAccessDenied
	}
	for _, target := range targets {
		if target.TargetType == "host" {
			err = s.Authorizer.AuthorizeHost(ctx, owner, target.TargetID, []string{authz.HostActionRead})
		} else if target.TargetType == "cluster" {
			err = s.Authorizer.Authorize(ctx, owner, authz.Target{ClusterID: target.TargetID, Namespace: target.Namespace, ClusterScoped: target.Namespace == "", Actions: []string{authz.ActionRead}})
		} else {
			return nil, ErrAccessDenied
		}
		if err != nil {
			return nil, ErrAccessDenied
		}
	}
	return run, nil
}
