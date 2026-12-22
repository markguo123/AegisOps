package service

import (
	"context"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestMyAccessUsesDependenciesAndExpiry(t *testing.T) {
	s := newArchiveStore(t)
	ctx := context.Background()
	if err := s.Roles().Create(ctx, &store.Role{ID: "user", Name: "user"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Users().Create(ctx, &store.User{ID: "u", Username: "u", RoleID: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"authorized", "hidden"} {
		if err := s.Clusters().Create(ctx, &store.Cluster{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewAccessRequests(s)
	before, err := svc.MyAccess(ctx, "u")
	if err != nil || len(before) != 0 {
		t.Fatalf("disclosed unauthorized assets: %v %v", before, err)
	}
	twoDays := time.Now().UTC().Add(48 * time.Hour)
	sevenDays := twoDays.Add(5 * 24 * time.Hour)
	grants := authz.New(s)
	for _, in := range []authz.ResourceGrantRequest{
		{UserID: "u", ClusterID: "authorized", ScopeType: "namespace", Namespaces: []string{"orders"}, Actions: []string{"read"}, ExpiresAt: &twoDays},
		{UserID: "u", ClusterID: "authorized", ScopeType: "namespace", Namespaces: []string{"orders"}, Actions: []string{"logs"}, ExpiresAt: &sevenDays},
	} {
		if _, err := grants.CreateResourceGrant(ctx, in, "u"); err != nil {
			t.Fatal(err)
		}
	}
	view, err := svc.MyAccess(ctx, "u")
	if err != nil || len(view) != 1 || len(view[0].Namespaces) != 1 {
		t.Fatalf("access: %+v %v", view, err)
	}
	caps := view[0].Namespaces[0].Capabilities
	if len(caps) != 1 || caps[0].ID != "diagnose" || caps[0].ExpiresAt == nil || !caps[0].ExpiresAt.Equal(twoDays) {
		t.Fatalf("diagnosis outlives read: %+v", caps)
	}
	added, err := grants.CreateResourceGrant(ctx, authz.ResourceGrantRequest{UserID: "u", ClusterID: "authorized", ScopeType: "namespace", Namespaces: []string{"orders"}, Actions: []string{"read"}, ExpiresAt: &sevenDays}, "u")
	if err != nil {
		t.Fatal(err)
	}
	view, err = svc.MyAccess(ctx, "u")
	if err != nil || !view[0].Namespaces[0].Capabilities[0].ExpiresAt.Equal(sevenDays) {
		t.Fatalf("did not merge coverage: %+v %v", view, err)
	}
	if err = s.AuthzGrants().Delete(ctx, added.GrantID); err != nil {
		t.Fatal(err)
	}
	view, err = svc.MyAccess(ctx, "u")
	if err != nil || !view[0].Namespaces[0].Capabilities[0].ExpiresAt.Equal(twoDays) {
		t.Fatalf("revocation not reflected: %+v %v", view, err)
	}
}
