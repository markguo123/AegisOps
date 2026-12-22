package authz

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

type ClusterRoleBindings struct {
	Revision int64                      `json:"revision"`
	Items    []store.ClusterRoleBinding `json:"items"`
}

type ClusterRoleBindingChange struct {
	ExpectedRevision *int64                     `json:"expectedRevision"`
	Upsert           []store.ClusterRoleBinding `json:"upsert"`
	RemoveIDs        []string                   `json:"removeBindingIds"`
	Reason           string                     `json:"reason"`
}

func (s *Service) ClusterRoleBindings(ctx context.Context, userID string) (ClusterRoleBindings, error) {
	st := s.st.ClusterRoleBindings()
	revision, err := st.Revision(ctx, userID)
	if err != nil {
		return ClusterRoleBindings{}, err
	}
	items, err := st.List(ctx, userID)
	if err != nil {
		return ClusterRoleBindings{}, err
	}
	current, err := st.Revision(ctx, userID)
	if err != nil {
		return ClusterRoleBindings{}, err
	}
	if revision != current {
		return ClusterRoleBindings{}, store.ErrConcurrentUpdate
	}
	return ClusterRoleBindings{Revision: revision, Items: items}, nil
}

func (s *Service) ChangeClusterRoleBindings(ctx context.Context, userID, actorID string, change ClusterRoleBindingChange) error {
	current, err := s.ClusterRoleBindings(ctx, userID)
	if err != nil {
		return err
	}
	if err = PrepareClusterBindings(current, &change); err != nil {
		return err
	}
	if err = s.st.ClusterRoleBindings().Put(ctx, userID, actorID, *change.ExpectedRevision, change.Upsert, change.RemoveIDs); err != nil {
		return err
	}
	InvalidateAuthorization()
	return nil
}

// PrepareClusterBindings validates and assigns server-generated IDs before the transactional write.
func PrepareClusterBindings(current ClusterRoleBindings, change *ClusterRoleBindingChange) error {
	change.Reason = strings.TrimSpace(change.Reason)
	if change.ExpectedRevision == nil || *change.ExpectedRevision < 0 || change.Reason == "" || len(change.Reason) > 2048 || len(change.Upsert)+len(change.RemoveIDs) == 0 || len(change.Upsert)+len(change.RemoveIDs) > 100 {
		return fmt.Errorf("%w: invalid cluster role binding change", ErrInvalid)
	}
	if current.Revision != *change.ExpectedRevision {
		return store.ErrConcurrentUpdate
	}
	currentIDs := map[string]string{}
	for _, b := range current.Items {
		currentIDs[b.ID] = b.ClusterID
	}
	seen := map[string]bool{}
	for _, id := range change.RemoveIDs {
		cluster := currentIDs[id]
		if cluster == "" || seen[cluster] {
			return fmt.Errorf("%w: invalid binding removal", ErrInvalid)
		}
		seen[cluster] = true
	}
	now := time.Now()
	for i := range change.Upsert {
		b := &change.Upsert[i]
		if b.ClusterID == "" || b.ClusterID == "*" || seen[b.ClusterID] || (b.ExpiresAt != nil && !b.ExpiresAt.After(now)) {
			return fmt.Errorf("%w: invalid cluster or expiry", ErrInvalid)
		}
		seen[b.ClusterID] = true
		if b.Delegation != nil {
			if err := validateDelegationPolicy(*b.Delegation); err != nil {
				return err
			}
		}
		b.ID = newID()
		b.Reason = change.Reason
	}
	return nil
}
