package store

import (
	"context"
	"testing"
	"time"
)

func TestClusterDelegationMySQL(t *testing.T) {
	ctx := context.Background()
	st := openMySQLIsolated(t)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"admin", "user"} {
		if err := st.Roles().Create(ctx, &Role{ID: role, Name: role}); err != nil {
			t.Fatal(err)
		}
	}
	for _, user := range []*User{
		{ID: "owner", Username: "owner", RoleID: "admin", Status: "active"},
		{ID: "issuer", Username: "issuer", RoleID: "user", Status: "active"},
		{ID: "recipient", Username: "recipient", RoleID: "user", Status: "active"},
	} {
		if err := st.Users().Create(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Clusters().Create(ctx, &Cluster{ID: "prod", Name: "prod"}); err != nil {
		t.Fatal(err)
	}
	users := st.Users().(*userStore)
	profile := &User{ID: "portalTest", Username: "portal-generated", RoleID: "user", Status: "active", DisplayName: "测试姓名", Email: "Team_7@example.org"}
	mutation := &UserBindings{ActorID: "owner", Upsert: []ClusterRoleBinding{{ID: "portal-binding", ClusterID: "prod", Reason: "test"}}}
	if err := users.SaveUser(ctx, profile, true, mutation); err != nil {
		t.Fatal(err)
	}
	result, err := users.SearchUsers(ctx, UserSearch{Terms: []string{"测试姓", "TEAM_7"}, Roles: []string{"cluster_admin"}, Page: 1, PageSize: 20})
	if err != nil || result.Total != 1 || len(result.Items) != 1 || len(result.Items[0].ManagedClusters) != 1 {
		t.Fatalf("combined account search failed: %v", err)
	}
	policy := &DelegationPolicy{Namespaces: []string{"orders"}, Actions: []string{"read"}, MaxDays: 7}
	if err := st.ClusterRoleBindings().Put(ctx, "issuer", "owner", 0, []ClusterRoleBinding{{ID: "parent", ClusterID: "prod", Delegation: policy}}, nil); err != nil {
		t.Fatal(err)
	}
	child := ClusterDelegation{ID: "child", ParentBindingID: "parent", UserID: "recipient", ClusterID: "prod", IssuedBy: "issuer", Namespaces: []string{"orders"}, Actions: []string{"read"}, ExpiresAt: time.Now().UTC().Add(time.Hour), Reason: "MySQL integration test"}
	if err := st.ClusterDelegations().Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		grants, err := st.ClusterDelegations().Effective(ctx, "recipient", "prod", time.Now().UTC())
		if err != nil || len(grants) != want {
			t.Fatalf("effective delegations=%d want=%d err=%v", len(grants), want, err)
		}
	}
	check(1)
	if err := st.ClusterRoleBindings().Put(ctx, "issuer", "owner", 1, nil, []string{"parent"}); err != nil {
		t.Fatal(err)
	}
	check(0)
	var revoked int
	if err := st.(*dbStore).db.QueryRowContext(ctx, "SELECT COUNT(*) FROM cluster_delegations WHERE id=? AND revoked_at IS NOT NULL", "child").Scan(&revoked); err != nil || revoked != 1 {
		t.Fatalf("revocation history=%d err=%v", revoked, err)
	}
}
