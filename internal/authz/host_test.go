package authz

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestHostAuthorization(t *testing.T) {
	svc, st, uid := newTestService(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"prod", "stage"} {
		must(st.Clusters().Create(ctx, &store.Cluster{ID: id, Name: id}))
	}
	for _, spec := range []store.HostSpec{
		{HostID: "prod-1", ClusterID: "prod", NodeUID: "node-1", DisplayName: "node-1"},
		{HostID: "prod-2", ClusterID: "prod", NodeUID: "node-2", DisplayName: "node-2"},
		{HostID: "stage-1", ClusterID: "stage", NodeUID: "node-1", DisplayName: "node-1"},
		{HostID: "standalone", NodeUID: "standalone", DisplayName: "standalone"},
	} {
		must(st.(store.HostStore).CreateHost(ctx, spec))
	}

	check := func(userID, hostID, denied string, actions ...string) {
		t.Helper()
		err := svc.AuthorizeHost(ctx, userID, hostID, actions)
		if denied == "" {
			must(err)
		} else if err == nil || !strings.HasPrefix(err.Error(), denied+":") {
			t.Fatalf("user %s host %s actions %v: got %v, want %s", userID, hostID, actions, err, denied)
		}
	}
	grant := func(hostID, clusterID string, actions ...string) *store.AuthzGrant {
		t.Helper()
		g, err := svc.CreateHostGrant(ctx, HostGrantRequest{UserID: uid, HostID: hostID, ClusterID: clusterID, Actions: actions}, "admin")
		must(err)
		return g
	}

	single := grant("prod-1", "", HostActionRead)
	check(uid, "prod-1", "", HostActionRead)
	check(uid, "prod-1", "ACTION_DENIED", HostActionRead, HostActionManage)
	check(uid, "prod-2", "SCOPE_DENIED", HostActionRead)
	cluster := grant("", "prod", HostActionExecute)
	check(uid, "prod-1", "", HostActionRead, HostActionExecute)
	check(uid, "prod-2", "", HostActionExecute)
	check(uid, "stage-1", "SCOPE_DENIED", HostActionExecute)
	check(uid, "standalone", "SCOPE_DENIED", HostActionExecute)
	grant("standalone", "", HostActionManage)
	check(uid, "standalone", "", HostActionManage)
	check(uid, "standalone", "ACTION_DENIED", HostActionExecute)

	// Put a valid Kubernetes rule shape on a host-target row to exercise the discriminator.
	cluster.ScopeType = ScopeNamespace
	cluster.ResourceProfile = "builtin_namespaced"
	cluster.Namespaces = `["*"]`
	cluster.Permissions = `["read"]`
	must(st.AuthzGrants().Update(ctx, cluster))
	access, err := svc.EffectiveAccess(ctx, uid, "prod")
	must(err)
	if len(access.Rules) != 0 {
		t.Fatalf("host grant appeared in Kubernetes rules: %+v", access.Rules)
	}
	_, err = svc.ReplaceResourceGrant(ctx, cluster.ID, ResourceGrantRequest{
		UserID: uid, ClusterID: "prod", ScopeType: ScopeNamespace,
		Namespaces: []string{"*"}, Actions: []string{ActionRead},
	})
	if !errors.Is(err, ErrGrantNotFound) {
		t.Fatalf("replace host grant through Kubernetes API: %v", err)
	}
	_, getErr := svc.GetGrant(ctx, single.ID)
	_, updateErr := svc.UpdateGrant(ctx, single.ID, UpdateGrantRequest{})
	for _, err := range []error{getErr, updateErr, svc.DeleteGrant(ctx, single.ID)} {
		if !errors.Is(err, ErrGrantNotFound) {
			t.Fatalf("legacy API accessed host grant: %v", err)
		}
	}
	listed, err := svc.ListGrants(ctx)
	must(err)
	if len(listed) != 0 {
		t.Fatalf("legacy grant list contains host rows: %+v", listed)
	}

	u, err := st.Users().Get(ctx, uid)
	must(err)
	role, err := st.Roles().Get(ctx, u.RoleID)
	must(err)
	all, ids, err := svc.AuthorizedClusterIDs(ctx, u, role)
	must(err)
	if all || len(ids) != 0 {
		t.Fatalf("host grants gave report access: all=%v clusters=%v", all, ids)
	}

	_, err = svc.CreateResourceGrant(ctx, ResourceGrantRequest{
		UserID: uid, ClusterID: "stage", ScopeType: ScopeNamespace, Namespaces: []string{"*"},
		Actions: []string{ActionRead, ActionLogs, ActionOperate, ActionDestroy, ActionExec, ActionSecretRead},
	}, "admin")
	must(err)
	_, err = svc.CreateResourceGrant(ctx, ResourceGrantRequest{
		UserID: uid, ClusterID: "stage", ScopeType: ScopeCluster, Actions: []string{ActionRead},
	}, "admin")
	must(err)
	check(uid, "stage-1", "SCOPE_DENIED", HostActionRead)
	expired := time.Now().Add(-time.Hour)
	single.ExpiresAt = &expired
	must(st.AuthzGrants().Update(ctx, single))
	must(st.AuthzGrants().Delete(ctx, cluster.ID))
	check(uid, "prod-1", "SCOPE_DENIED", HostActionRead)

	admin, err := st.Users().GetByUsername(ctx, "admin")
	must(err)
	check(admin.ID, "standalone", "", HostActionRead, HostActionExecute, HostActionManage)
	check(admin.ID, "missing", "SCOPE_DENIED", HostActionRead)
	check(admin.ID, "standalone", "ACTION_DENIED")
	check(admin.ID, "standalone", "ACTION_DENIED", ActionExec)

	u.Status = StatusDisabled
	must(st.Users().Update(ctx, u))
	check(uid, "standalone", "SCOPE_DENIED", HostActionManage)
	_, err = svc.CreateHostGrant(ctx, HostGrantRequest{UserID: uid, HostID: "standalone", Actions: []string{HostActionManage}}, "admin")
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("created grant for inactive user: %v", err)
	}
}

func TestCreateHostGrantValidation(t *testing.T) {
	svc, st, uid := newTestService(t)
	ctx := context.Background()
	if err := st.(store.HostStore).CreateHost(ctx, store.HostSpec{HostID: "host", NodeUID: "node", DisplayName: "host"}); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		req  HostGrantRequest
	}{
		{"missing scope", HostGrantRequest{Actions: []string{HostActionRead}}},
		{"both scopes", HostGrantRequest{HostID: "host", ClusterID: "cluster", Actions: []string{HostActionRead}}},
		{"unknown host", HostGrantRequest{HostID: "missing", Actions: []string{HostActionRead}}},
		{"unknown cluster", HostGrantRequest{ClusterID: "missing", Actions: []string{HostActionRead}}},
		{"missing actions", HostGrantRequest{HostID: "host"}},
		{"invalid action", HostGrantRequest{HostID: "host", Actions: []string{ActionExec}}},
		{"expired grant", HostGrantRequest{HostID: "host", Actions: []string{HostActionRead}, ExpiresAt: &expired}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.UserID = uid
			if _, err := svc.CreateHostGrant(ctx, tc.req, "admin"); !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
		})
	}
}
