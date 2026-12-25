package authz

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestResourceGrantsPreserveNamespaceAndClusterBoundaries(t *testing.T) {
	s, st, uid := newTestService(t)
	ctx := context.Background()
	for _, id := range []string{"prod", "stage"} {
		if err := st.Clusters().Create(ctx, &store.Cluster{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	grant := func(cluster, ns string, actions ...string) *AccessRule {
		t.Helper()
		r, err := s.CreateResourceGrant(ctx, ResourceGrantRequest{UserID: uid, ClusterID: cluster, ScopeType: ScopeNamespace, Namespaces: []string{ns}, Actions: actions}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	grant("prod", "orders", ActionRead, ActionLogs)
	grant("prod", "testing", ActionRead, ActionOperate)
	destroy := grant("prod", "orders", ActionDestroy)
	grant("stage", "orders", ActionRead, ActionOperate, ActionDestroy)
	for _, tc := range []struct {
		name, cluster, ns string
		clusterScoped     bool
		action            string
		allowed           bool
	}{
		{"read prod", "prod", "orders", false, ActionRead, true},
		{"logs prod", "prod", "orders", false, ActionLogs, true},
		{"prod read not write", "prod", "orders", false, ActionOperate, false},
		{"destroy needs operate in same namespace", "prod", "orders", false, ActionDestroy, false},
		{"destroy not leaked", "prod", "testing", false, ActionDestroy, false},
		{"operate testing", "prod", "testing", false, ActionOperate, true},
		{"explicit stage grant", "stage", "orders", false, ActionDestroy, true},
		{"no implicit node", "prod", "", true, ActionRead, false},
		{"no empty cluster", "", "orders", false, ActionRead, false},
		{"namespace read includes secret", "prod", "orders", false, ActionSecretRead, true},
		{"secret outside scope denied", "prod", "other", false, ActionSecretRead, false},
		{"no exec", "prod", "testing", false, "exec", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Authorize(ctx, uid, Target{ClusterID: tc.cluster, Namespace: tc.ns, ClusterScoped: tc.clusterScoped, Actions: []string{tc.action}})
			if (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v err=%v", tc.allowed, err)
			}
		})
	}
	if err := s.DeleteGrant(ctx, destroy.GrantID); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, uid, Target{ClusterID: "prod", Namespace: "orders", Actions: []string{ActionDestroy}}); err == nil {
		t.Fatal("revoked grant accepted")
	}
	_, err := s.CreateResourceGrant(ctx, ResourceGrantRequest{UserID: uid, ClusterID: "prod", ScopeType: ScopeCluster, Actions: []string{ActionRead}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, uid, Target{ClusterID: "prod", ClusterScoped: true, Actions: []string{ActionRead}}); err != nil {
		t.Fatal(err)
	}
}

func TestResourceAccessDoesNotTrustRoleUsernameOrLegacyGrant(t *testing.T) {
	s, st, uid := newTestService(t)
	ctx := context.Background()
	if err := st.Clusters().Create(ctx, &store.Cluster{ID: "prod", Name: "prod"}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []*store.AuthzGrant{
		{ID: "legacy", PrincipalType: "user", PrincipalID: uid, ClusterID: "prod", Namespaces: `["*"]`, Permissions: `["*"]`},
		{ID: "username", PrincipalType: "user", PrincipalID: "alice", ClusterID: "prod", ScopeType: ScopeNamespace, ResourceProfile: "builtin_namespaced", Namespaces: `["orders"]`, Permissions: `["read"]`},
		{ID: "group", PrincipalType: "group", PrincipalID: uid, ClusterID: "prod", ScopeType: ScopeNamespace, ResourceProfile: "builtin_namespaced", Namespaces: `["orders"]`, Permissions: `["read"]`},
	} {
		if err := st.AuthzGrants().Create(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Authorize(ctx, uid, Target{ClusterID: "prod", Namespace: "orders", Actions: []string{ActionRead}}); err == nil {
		t.Fatal("legacy or username/group granted access")
	}
	admin, err := st.Users().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, admin.ID, Target{ClusterID: "prod", ClusterScoped: true, Actions: []string{ActionRead}}); err != nil {
		t.Fatalf("platform admin should access a registered cluster without grants: %v", err)
	}
	if err := s.Authorize(ctx, admin.ID, Target{ClusterID: "prod", Namespace: "orders", Actions: []string{ActionDestroy}}); err != nil {
		t.Fatalf("platform admin should operate without self-grants: %v", err)
	}
	access, err := s.EffectiveAccess(ctx, admin.ID, "prod")
	if err != nil {
		t.Fatal(err)
	}
	limited := access.Coverage().Limit(access)
	for _, action := range []string{ActionOperate, ActionSecretRead} {
		if err := limited.Check(Target{ClusterID: "prod", Namespace: "orders", Actions: []string{action}}); err != nil {
			t.Fatalf("new admin conversation should retain %s: %v", action, err)
		}
	}
	if err := s.Authorize(ctx, admin.ID, Target{ClusterID: "prod", ClusterScoped: true, Actions: []string{ActionShell}}); err != nil {
		t.Fatalf("platform admin should have full registered-cluster scope: %v", err)
	}
	available, err := s.AccessibleClusters(ctx, admin.ID)
	if err != nil || len(available) != 1 || available[0].ID != "prod" {
		t.Fatalf("admin should see registered cluster without grants: clusters=%v err=%v", available, err)
	}
	if err := s.Authorize(ctx, admin.ID, Target{ClusterID: "missing", Namespace: "orders", Actions: []string{ActionRead}}); err == nil {
		t.Fatal("admin must still select a registered cluster")
	}
}

func TestResourceGrantValidationAndLiveRevocation(t *testing.T) {
	s, st, uid := newTestService(t)
	ctx := context.Background()
	if err := st.Clusters().Create(ctx, &store.Cluster{ID: "prod", Name: "prod"}); err != nil {
		t.Fatal(err)
	}
	for _, req := range []ResourceGrantRequest{
		{UserID: uid, ScopeType: ScopeNamespace, Namespaces: []string{"orders"}, Actions: []string{ActionRead}},
		{UserID: "alice", ClusterID: "prod", ScopeType: ScopeNamespace, Namespaces: []string{"orders"}, Actions: []string{ActionRead}},
		{UserID: uid, ClusterID: "missing", ScopeType: ScopeNamespace, Namespaces: []string{"orders"}, Actions: []string{ActionRead}},
		{UserID: uid, ClusterID: "prod", ScopeType: ScopeNamespace, Namespaces: []string{"*", "orders"}, Actions: []string{ActionRead}},
		{UserID: uid, ClusterID: "prod", ScopeType: ScopeNamespace, Namespaces: []string{"order*"}, Actions: []string{ActionRead}},
		{UserID: uid, ClusterID: "prod", ScopeType: ScopeCluster, Namespaces: []string{"orders"}, Actions: []string{ActionRead}},
		{UserID: uid, ClusterID: "prod", ScopeType: ScopeNamespace, Namespaces: []string{"orders"}, Actions: []string{"*"}},
	} {
		if _, err := s.CreateResourceGrant(ctx, req, "admin"); err == nil {
			t.Fatalf("invalid grant accepted: %+v", req)
		}
	}
	r, err := s.CreateResourceGrant(ctx, ResourceGrantRequest{UserID: uid, ClusterID: "prod", ScopeType: ScopeNamespace, Namespaces: []string{"orders"}, Actions: []string{ActionRead}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	target := Target{ClusterID: "prod", Namespace: "orders", Actions: []string{ActionRead}}
	if err := s.Authorize(ctx, uid, target); err != nil {
		t.Fatal(err)
	}
	raw, _ := st.AuthzGrants().Get(ctx, r.GrantID)
	past := time.Now().Add(-time.Minute)
	raw.ExpiresAt = &past
	if err := st.AuthzGrants().Update(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, uid, target); err == nil {
		t.Fatal("expired grant accepted")
	}
	raw.ExpiresAt = nil
	if err := st.AuthzGrants().Update(ctx, raw); err != nil {
		t.Fatal(err)
	}
	u, _ := st.Users().Get(ctx, uid)
	u.Status = "disabled"
	if err := st.Users().Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := s.Authorize(ctx, uid, target); err == nil {
		t.Fatal("disabled user accepted")
	}
}

func TestClusterAdministratorBindingIsolation(t *testing.T) {
	ctx := context.Background()
	svc, st, userID := newTestService(t)
	admin, err := st.Users().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	for _, cluster := range []string{"prod-a", "prod-b", "stage"} {
		if err := st.Clusters().Create(ctx, &store.Cluster{ID: cluster, Name: cluster}); err != nil {
			t.Fatal(err)
		}
	}
	revision := int64(0)
	change := ClusterRoleBindingChange{ExpectedRevision: &revision, Reason: "test scope", Upsert: []store.ClusterRoleBinding{{ClusterID: "prod-a"}, {ClusterID: "prod-b"}}}
	if err := svc.ChangeClusterRoleBindings(ctx, userID, admin.ID, change); err != nil {
		t.Fatal(err)
	}
	check := func(cluster string, scoped bool, namespace, action string, want bool) {
		t.Helper()
		err := svc.Authorize(ctx, userID, Target{ClusterID: cluster, Namespace: namespace, ClusterScoped: scoped, Actions: []string{action}})
		if (err == nil) != want {
			t.Fatalf("%s/%s %s: %v", cluster, namespace, action, err)
		}
	}
	check("prod-a", true, "", ActionOperate, true)
	check("prod-a", false, "future-namespace", ActionOperate, true)
	check("prod-a", false, "future-namespace", ActionDestroy, false)
	check("prod-b", false, "orders", ActionRead, true)
	check("stage", true, "", ActionRead, false)
	searchable := st.Users().(interface {
		SearchUsers(context.Context, store.UserSearch) (store.UserPage, error)
	})
	page, err := searchable.SearchUsers(ctx, store.UserSearch{Terms: []string{"集群管"}, Roles: []string{"cluster_admin"}, Page: 1, PageSize: 20})
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != userID || page.Items[0].DisplayRole != "cluster_admin" {
		t.Fatalf("search cluster administrators: %+v %v", page, err)
	}

	if err := svc.ChangeClusterRoleBindings(ctx, userID, admin.ID, change); !errors.Is(err, store.ErrConcurrentUpdate) {
		t.Fatalf("stale update: %v", err)
	}
	bindings, err := svc.ClusterRoleBindings(ctx, userID)
	if err != nil || len(bindings.Items) != 2 {
		t.Fatalf("bindings=%+v err=%v", bindings, err)
	}
	if err := svc.ChangeClusterRoleBindings(ctx, userID, admin.ID, ClusterRoleBindingChange{
		ExpectedRevision: &bindings.Revision, Reason: "remove prod-a", RemoveIDs: []string{bindings.Items[0].ID},
	}); err != nil {
		t.Fatal(err)
	}
	check("prod-a", false, "future-namespace", ActionRead, false)
	check("prod-b", false, "orders", ActionRead, true)
}

func TestLimitedDelegationCascadesWithoutTouchingDirectGrant(t *testing.T) {
	ctx := context.Background()
	svc, st, actor := newTestService(t)
	owner, err := st.Users().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := st.Users().Get(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	recipient := &store.User{ID: "recipient", Username: "recipient", RoleID: issuer.RoleID, Status: "active"}
	if err = st.Users().Create(ctx, recipient); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"prod", "stage"} {
		if err = st.Clusters().Create(ctx, &store.Cluster{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	policy := &store.DelegationPolicy{Namespaces: []string{"orders", "audit"}, Actions: []string{ActionRead, ActionLogs}, MaxDays: 7}
	revision := int64(0)
	bind := func(p *store.DelegationPolicy) {
		t.Helper()
		if err := svc.ChangeClusterRoleBindings(ctx, actor, owner.ID, ClusterRoleBindingChange{ExpectedRevision: &revision, Reason: "test", Upsert: []store.ClusterRoleBinding{{ClusterID: "prod", Delegation: p}}}); err != nil {
			t.Fatal(err)
		}
		revision++
	}
	bind(policy)
	input := DelegateRequest{Username: "recipient", Namespaces: []string{"orders"}, Actions: []string{ActionRead}, ExpiresAt: time.Now().Add(time.Hour), Reason: "investigation"}
	reject := func(cluster string, req DelegateRequest) {
		t.Helper()
		if _, err := svc.Delegate(ctx, actor, cluster, req); !errors.Is(err, store.ErrDelegationDenied) && !errors.Is(err, ErrInvalid) {
			t.Fatalf("unexpected result: %v", err)
		}
	}
	reject("stage", input)
	invalid := input
	invalid.Namespaces = []string{"*"}
	reject("prod", invalid)
	invalid = input
	invalid.Actions = []string{ActionRead, ActionOperate}
	reject("prod", invalid)
	invalid = input
	invalid.ExpiresAt = time.Now().AddDate(0, 0, 8)
	reject("prod", invalid)
	invalid = input
	invalid.Username = issuer.Username
	reject("prod", invalid)
	g, err := svc.Delegate(ctx, actor, "prod", input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Delegate(ctx, recipient.ID, "prod", input); !errors.Is(err, store.ErrDelegationDenied) {
		t.Fatalf("recipient could redelegate: %v", err)
	}
	if _, err := svc.CreateResourceGrant(ctx, ResourceGrantRequest{UserID: recipient.ID, ClusterID: "prod", ScopeType: ScopeNamespace, Namespaces: []string{"audit"}, Actions: []string{ActionRead}}, owner.ID); err != nil {
		t.Fatal(err)
	}
	check := func(ns string, want bool) {
		t.Helper()
		err := svc.Authorize(ctx, recipient.ID, Target{ClusterID: "prod", Namespace: ns, Actions: []string{ActionRead}})
		if (err == nil) != want {
			t.Fatalf("%s: %v", ns, err)
		}
	}
	check("orders", true)
	check("audit", true)
	if effective, err := st.ClusterDelegations().Effective(ctx, recipient.ID, "prod", g.ExpiresAt); err != nil || len(effective) != 0 {
		t.Fatalf("delegation must expire at its deadline: %+v %v", effective, err)
	}

	if err := svc.RevokeDelegatedGrant(ctx, actor, "prod", g.ID); err != nil {
		t.Fatal(err)
	}
	check("orders", false)
	if _, err = svc.Delegate(ctx, actor, "prod", input); err != nil {
		t.Fatal(err)
	}
	bind(nil)
	check("orders", false)
	check("audit", true)
	bind(policy)
	check("orders", false)
	if _, err = svc.Delegate(ctx, actor, "prod", input); err != nil {
		t.Fatal(err)
	}
	issuer.Status = "disabled"
	if err = st.Users().Update(ctx, issuer); err != nil {
		t.Fatal(err)
	}
	check("orders", false)
	issuer.Status = "active"
	if err = st.Users().Update(ctx, issuer); err != nil {
		t.Fatal(err)
	}
	check("orders", false)
	check("audit", true)
}
