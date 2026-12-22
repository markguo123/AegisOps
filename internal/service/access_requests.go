package service

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type AccessRequests struct {
	st    store.Store
	authz *authz.Service
}

func NewAccessRequests(st store.Store) *AccessRequests {
	return &AccessRequests{st: st, authz: authz.New(st)}
}

func (s *AccessRequests) Queue(ctx context.Context, actor string, offset, limit int) ([]store.AdminAccessRequest, error) {
	return s.st.AccessRequests().ReviewQueue(ctx, actor, offset, limit)
}
func (s *AccessRequests) History(ctx context.Context, actor string, f store.AccessRequestSearch) ([]store.AdminAccessRequest, error) {
	return s.st.AccessRequests().Search(ctx, actor, f)
}
func (s *AccessRequests) Review(ctx context.Context, actor, id string) (store.AdminAccessRequest, error) {
	r, err := s.st.AccessRequests().ReviewDetail(ctx, actor, id)
	if err != nil {
		return r, err
	}
	r.CoveredActions = []string{}
	r.MissingActions = []string{}
	r.MaxDurationDays = store.MaxApprovalDays(r.Request.Input)
	u, err := s.st.Users().Get(ctx, actor)
	if err != nil {
		return r, err
	}
	role, err := s.st.Roles().Get(ctx, u.RoleID)
	if err != nil {
		return r, err
	}
	r.CanApproveLongTerm = role.Name == "admin"
	if role.Name != "admin" {
		r.MaxDurationDays = 0
		bindings, err := s.st.ClusterRoleBindings().List(ctx, actor)
		if err != nil {
			return r, err
		}
		for _, b := range bindings {
			if b.ClusterID != r.ClusterID || b.Delegation == nil {
				continue
			}
			days := min(b.Delegation.MaxDays, store.MaxApprovalDays(r.Request.Input))
			if b.ExpiresAt != nil {
				r.MaxExpiresAt = b.ExpiresAt
				remaining := time.Until(*b.ExpiresAt)
				days = min(days, max(0, int((remaining+24*time.Hour-1)/(24*time.Hour))))
			}
			r.MaxDurationDays = days
		}
	}
	r.GrantState = "none"
	if r.Request.Approval != nil {
		r.GrantState = "unverifiable"
	}
	if r.ClusterID == "" || r.Request.Target == nil {
		return r, nil
	}
	if _, err = s.st.Clusters().Get(ctx, r.ClusterID); errors.Is(err, store.ErrNotFound) {
		r.MissingActions = append(r.MissingActions, r.Request.Actions...)
		return r, nil
	} else if err != nil {
		return r, err
	}
	a, err := s.authz.EffectiveAccess(ctx, r.ApplicantID, r.ClusterID)
	if err != nil {
		return r, err
	}
	var end *time.Time
	if !r.Request.Input.LongTerm {
		v := time.Now().AddDate(0, 0, r.Request.Input.DurationDays)
		end = &v
	}
	for _, action := range r.Request.Actions {
		covered := false
		for _, rule := range a.Rules {
			if rule.ScopeType != authz.ScopeNamespace || (!slices.Contains(rule.Namespaces, r.Request.Target.Namespace) && !slices.Contains(rule.Namespaces, "*")) || !slices.Contains(rule.Actions, action) {
				continue
			}
			// 长期申请的全期覆盖只认不设到期的来源；限时申请按申请截止时间比较。
			if end == nil {
				if rule.ExpiresAt == nil {
					covered = true
					break
				}
				continue
			}
			if rule.ExpiresAt == nil || !rule.ExpiresAt.Before(*end) {
				covered = true
				break
			}
		}
		if covered {
			r.CoveredActions = append(r.CoveredActions, action)
		} else {
			r.MissingActions = append(r.MissingActions, action)
		}
	}
	// 审批结果与当前授权状态分开：这里只回答本单批准的动作现在能否核实到。
	if r.Request.Approval != nil {
		active := 0
		for _, action := range r.Request.Approval.Actions {
			if a.Check(authz.Target{ClusterID: r.ClusterID, Namespace: r.Request.Target.Namespace, Actions: []string{action}}) == nil {
				active++
			}
		}
		switch {
		case active == len(r.Request.Approval.Actions):
			r.GrantState = "active"
		case active > 0:
			r.GrantState = "partial"
		default:
			r.GrantState = "inactive"
		}
	}
	return r, nil
}
func (s *AccessRequests) Decide(ctx context.Context, actor, id, key string, d store.RequestDecision) (store.AdminAccessRequest, error) {
	r, err := s.st.AccessRequests().Decide(ctx, actor, id, key, d)
	if err == nil {
		authz.InvalidateAuthorization()
	}
	return r, err
}
func (s *AccessRequests) Notifications(ctx context.Context, owner string) ([]store.AccessNotification, error) {
	return s.st.AccessRequests().Notifications(ctx, owner)
}
func (s *AccessRequests) Submit(ctx context.Context, owner, key string, in store.AccessRequestInput) (store.AccessRequest, error) {
	return s.st.AccessRequests().Submit(ctx, owner, key, in)
}
func (s *AccessRequests) List(ctx context.Context, owner string, offset, limit int) ([]store.AccessRequest, error) {
	return s.st.AccessRequests().ListOwn(ctx, owner, offset, limit)
}
func (s *AccessRequests) Get(ctx context.Context, owner, id string) (store.AccessRequest, error) {
	return s.st.AccessRequests().GetOwn(ctx, owner, id)
}
func (s *AccessRequests) Act(ctx context.Context, owner, id string, a store.AccessRequestAction) (store.AccessRequest, error) {
	return s.st.AccessRequests().ActOwn(ctx, owner, id, a)
}

type MyCapability struct {
	ID        string     `json:"id"`
	ExpiresAt *time.Time `json:"expiresAt"`
}
type MyNamespaceAccess struct {
	Namespace    string         `json:"namespace"`
	Capabilities []MyCapability `json:"capabilities"`
}
type MyClusterAccess struct {
	ClusterID  string              `json:"clusterId"`
	Name       string              `json:"name"`
	Rules      []authz.AccessRule  `json:"rules"`
	Namespaces []MyNamespaceAccess `json:"namespaces"`
}

// MyAccess reveals only targets with a currently usable read scope. It uses
// EffectiveAccess, not report permissions, catalog discovery or live API calls.
func (s *AccessRequests) MyAccess(ctx context.Context, owner string) ([]MyClusterAccess, error) {
	clusters, err := s.st.Clusters().List(ctx)
	if err != nil {
		return nil, err
	}
	out := []MyClusterAccess{}
	now := time.Now()
	for _, c := range clusters {
		a, err := s.authz.EffectiveAccess(ctx, owner, c.ID)
		if err != nil {
			return nil, err
		}
		view := MyClusterAccess{ClusterID: c.ID, Name: c.Name, Rules: []authz.AccessRule{}, Namespaces: []MyNamespaceAccess{}}
		names := map[string]bool{}
		visible := false
		for _, rule := range a.Rules {
			if rule.ExpiresAt != nil && !rule.ExpiresAt.After(now) {
				continue
			}
			view.Rules = append(view.Rules, rule)
			if rule.ScopeType == authz.ScopeCluster && a.Check(authz.Target{ClusterID: c.ID, ClusterScoped: true, Actions: []string{authz.ActionRead}}) == nil {
				visible = true
			}
			for _, ns := range rule.Namespaces {
				names[ns] = true
			}
		}
		ordered := []string{}
		for ns := range names {
			ordered = append(ordered, ns)
		}
		sort.Strings(ordered)
		for _, ns := range ordered {
			if a.Check(authz.Target{ClusterID: c.ID, Namespace: ns, Actions: []string{authz.ActionRead}}) != nil {
				continue
			}
			visible = true
			n := MyNamespaceAccess{Namespace: ns, Capabilities: []MyCapability{}}
			for _, cap := range []string{"diagnose", "operate", "exec"} {
				actions, _ := store.RequestActions([]string{cap})
				if a.Check(authz.Target{ClusterID: c.ID, Namespace: ns, Actions: actions}) != nil {
					continue
				}
				var deadline *time.Time
				for _, action := range actions {
					var latest *time.Time
					unlimited := false
					for _, rule := range view.Rules {
						if rule.ScopeType != authz.ScopeNamespace || (!slices.Contains(rule.Namespaces, ns) && !slices.Contains(rule.Namespaces, "*")) || !slices.Contains(rule.Actions, action) {
							continue
						}
						if rule.ExpiresAt == nil {
							unlimited = true
							break
						}
						if latest == nil || rule.ExpiresAt.After(*latest) {
							latest = rule.ExpiresAt
						}
					}
					if !unlimited && latest != nil && (deadline == nil || latest.Before(*deadline)) {
						v := *latest
						deadline = &v
					}
				}
				n.Capabilities = append(n.Capabilities, MyCapability{ID: cap, ExpiresAt: deadline})
			}
			view.Namespaces = append(view.Namespaces, n)
		}
		if visible {
			out = append(out, view)
		}
	}
	return out, nil
}
