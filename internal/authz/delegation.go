package authz

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/apimachinery/pkg/util/validation"
)

func validateDelegationPolicy(p store.DelegationPolicy) error {
	if len(p.Namespaces) == 0 || len(p.Namespaces) > 64 || len(p.Actions) == 0 || len(p.Actions) > 4 || p.MaxDays < 1 || p.MaxDays > 365 {
		return fmt.Errorf("%w: invalid delegation policy", ErrInvalid)
	}
	for _, ns := range p.Namespaces {
		if len(validation.IsDNS1123Label(ns)) != 0 {
			return fmt.Errorf("%w: invalid delegation namespace", ErrInvalid)
		}
	}
	for _, action := range p.Actions {
		switch action {
		case ActionRead, ActionLogs, ActionOperate, ActionExec:
		default:
			return fmt.Errorf("%w: invalid delegation action", ErrInvalid)
		}
		if action != ActionRead && !slices.Contains(p.Actions, ActionRead) {
			return fmt.Errorf("%w: delegation requires read", ErrInvalid)
		}
		if action == ActionExec && !slices.Contains(p.Actions, ActionOperate) {
			return fmt.Errorf("%w: exec requires operate", ErrInvalid)
		}
	}
	return nil
}

type DelegateRequest struct {
	Username   string    `json:"username"`
	Namespaces []string  `json:"namespaces"`
	Actions    []string  `json:"actions"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Reason     string    `json:"reason"`
}

func (s *Service) DelegationBinding(ctx context.Context, actor, cluster string) (store.ClusterRoleBinding, error) {
	u, err := s.st.Users().Get(ctx, actor)
	if err != nil {
		return store.ClusterRoleBinding{}, err
	}
	role, err := s.st.Roles().Get(ctx, u.RoleID)
	if err != nil {
		return store.ClusterRoleBinding{}, err
	}
	if u.Status != "active" || role.Name != "user" {
		return store.ClusterRoleBinding{}, store.ErrDelegationDenied
	}
	bindings, err := s.st.ClusterRoleBindings().List(ctx, actor)
	if err != nil {
		return store.ClusterRoleBinding{}, err
	}
	for _, b := range bindings {
		if b.ClusterID == cluster && b.Delegation != nil && (b.ExpiresAt == nil || b.ExpiresAt.After(time.Now())) {
			return b, nil
		}
	}
	return store.ClusterRoleBinding{}, store.ErrDelegationDenied
}

func (s *Service) Delegate(ctx context.Context, actor, cluster string, req DelegateRequest) (store.ClusterDelegation, error) {
	binding, err := s.DelegationBinding(ctx, actor, cluster)
	if err != nil {
		return store.ClusterDelegation{}, err
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Username == "" || len(req.Username) > 128 || req.Reason == "" || len(req.Reason) > 2048 {
		return store.ClusterDelegation{}, ErrInvalid
	}
	if err = validateDelegationPolicy(store.DelegationPolicy{Namespaces: req.Namespaces, Actions: req.Actions, MaxDays: 1}); err != nil {
		return store.ClusterDelegation{}, err
	}
	recipient, err := s.st.Users().GetByUsername(ctx, req.Username)
	if err != nil || recipient.Username != req.Username {
		return store.ClusterDelegation{}, store.ErrDelegationDenied
	}
	g := store.ClusterDelegation{ID: newID(), ParentBindingID: binding.ID, UserID: recipient.ID, ClusterID: cluster, IssuedBy: actor,
		Namespaces: req.Namespaces, Actions: req.Actions, ExpiresAt: req.ExpiresAt.UTC(), Reason: req.Reason}
	if err = s.st.ClusterDelegations().Create(ctx, g); err != nil {
		return store.ClusterDelegation{}, err
	}
	InvalidateAuthorization()
	return g, nil
}

func (s *Service) RevokeDelegatedGrant(ctx context.Context, actor, cluster, id string) error {
	if _, err := s.DelegationBinding(ctx, actor, cluster); err != nil {
		return err
	}
	if err := s.st.ClusterDelegations().Revoke(ctx, actor, cluster, id); err != nil {
		return err
	}
	InvalidateAuthorization()
	return nil
}

func (s *Service) ListDelegatedGrants(ctx context.Context, actor, cluster string) ([]store.ClusterDelegation, error) {
	binding, err := s.DelegationBinding(ctx, actor, cluster)
	if err != nil {
		return nil, err
	}
	return s.st.ClusterDelegations().ListIssued(ctx, actor, binding.ID)
}
