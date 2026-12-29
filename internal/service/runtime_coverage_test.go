package service

import (
	"context"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"path/filepath"
	"testing"
)

func TestRuntimeCoverageRequiresNoTargetCredentialSource(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "runtime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := auth.New(db.Users(), db.Roles()).Bootstrap(ctx, "test-only-password"); err != nil {
		t.Fatal(err)
	}
	actor, err := db.Users().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Clusters().Create(ctx, &store.Cluster{ID: "cluster", Name: "cluster"}); err != nil {
		t.Fatal(err)
	}
	// No cluster service, cipher, target client or credential is available.
	p := PlatformAccess{Grants: authz.New(db)}
	c := authz.Coverage{Version: 1, ClusterID: "cluster", Targets: []authz.Target{{ClusterID: "cluster", Namespace: "prod", Actions: []string{authz.ActionRead}}}}
	if err := p.CheckCoverage(ctx, actor.ID, c, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckCoverage(ctx, actor.ID, c, func(context.Context) error { return errors.New("revoked") }); err == nil {
		t.Fatal("ignored revoked actor")
	}
	c.ClusterID = "other"
	if err := p.CheckCoverage(ctx, actor.ID, c, func(context.Context) error { return nil }); err == nil {
		t.Fatal("accepted a mismatched frozen target")
	}
}
