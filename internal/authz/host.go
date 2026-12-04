package authz

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

const (
	HostActionRead    = "read"
	HostActionExecute = "execute"
	HostActionManage  = "manage"
)

type HostGrantRequest struct {
	UserID    string     `json:"userId"`
	HostID    string     `json:"hostId"`
	ClusterID string     `json:"clusterId"`
	Actions   []string   `json:"actions"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

func validateHostActions(actions []string) error {
	if len(actions) == 0 {
		return fmt.Errorf("ACTION_DENIED: host action is required")
	}
	for _, action := range actions {
		switch action {
		case HostActionRead, HostActionExecute, HostActionManage:
		default:
			return fmt.Errorf("ACTION_DENIED: invalid host action %q", action)
		}
	}
	return nil
}

func (s *Service) getHost(ctx context.Context, hostID string) (*store.Host, error) {
	hosts, ok := s.st.(store.HostStore)
	if !ok {
		return nil, fmt.Errorf("host store unavailable")
	}
	return hosts.GetHost(ctx, hostID)
}

// AuthorizeHost evaluates live grants for a registered host.
func (s *Service) AuthorizeHost(ctx context.Context, userID, hostID string, actions []string) error {
	if err := validateHostActions(actions); err != nil {
		return err
	}
	u, err := s.st.Users().Get(ctx, userID)
	if err != nil {
		return fmt.Errorf("SCOPE_DENIED: load user: %w", err)
	}
	if u.Status != StatusActive {
		return fmt.Errorf("SCOPE_DENIED: user is not active")
	}
	host, err := s.getHost(ctx, hostID)
	if err != nil {
		return fmt.Errorf("SCOPE_DENIED: load host: %w", err)
	}
	role, err := s.st.Roles().Get(ctx, u.RoleID)
	if err != nil {
		return err
	}
	if role.Name == "admin" {
		return nil
	}
	grants, err := s.st.AuthzGrants().ListByPrincipal(ctx, "user", userID)
	if err != nil {
		return err
	}
	now := time.Now()
	matched := false
	allowed := map[string]bool{}
	for _, g := range grants {
		if g.TargetType != store.GrantTargetHost || (g.ExpiresAt != nil && !g.ExpiresAt.After(now)) {
			continue
		}
		clusterMatch := g.HostID == "" && g.ClusterID != "" && host.ClusterID.Valid && g.ClusterID == host.ClusterID.String
		hostMatch := g.HostID != "" && g.HostID == host.HostID
		if !hostMatch && !clusterMatch {
			continue
		}
		var granted []string
		if err := json.Unmarshal([]byte(g.Permissions), &granted); err != nil {
			return fmt.Errorf("ACTION_DENIED: decode host grant %s: %w", g.ID, err)
		}
		matched = true
		for _, action := range granted {
			allowed[action] = true
		}
	}
	if !matched {
		return fmt.Errorf("SCOPE_DENIED: no grant for requested host")
	}
	for _, action := range actions {
		if !allowed[action] {
			return fmt.Errorf("ACTION_DENIED: missing %s in requested host scope", action)
		}
	}
	return nil
}

// CreateHostGrant creates a grant for one host or all hosts in a registered cluster.
func (s *Service) CreateHostGrant(ctx context.Context, req HostGrantRequest, actorID string) (*store.AuthzGrant, error) {
	if (req.HostID == "") == (req.ClusterID == "") {
		return nil, fmt.Errorf("%w: exactly one of hostId and clusterId is required", ErrInvalid)
	}
	if err := validateHostActions(req.Actions); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		return nil, fmt.Errorf("%w: expiresAt must be in the future", ErrInvalid)
	}
	u, err := s.st.Users().Get(ctx, req.UserID)
	if err != nil || u.Status != StatusActive {
		return nil, fmt.Errorf("%w: active internal user is required", ErrInvalid)
	}
	if req.HostID != "" {
		if _, err := s.getHost(ctx, req.HostID); err != nil {
			return nil, fmt.Errorf("%w: load host: %w", ErrInvalid, err)
		}
	} else if _, err := s.st.Clusters().Get(ctx, req.ClusterID); err != nil {
		return nil, fmt.Errorf("%w: load cluster: %w", ErrInvalid, err)
	}

	actions, _ := json.Marshal(req.Actions)
	g := &store.AuthzGrant{
		ID: newID(), PrincipalType: "user", PrincipalID: req.UserID,
		TargetType: store.GrantTargetHost, HostID: req.HostID, ClusterID: req.ClusterID,
		Namespaces: "[]", Permissions: string(actions), ExpiresAt: cloneTime(req.ExpiresAt), CreatedBy: actorID,
	}
	if err := s.st.AuthzGrants().Create(ctx, g); err != nil {
		return nil, err
	}
	InvalidateAuthorization()
	return g, nil
}
