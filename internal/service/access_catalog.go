package service

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// AccessCatalog exposes only administrator-curated discovery metadata. It
// never constructs a Kubernetes client or enumerates namespaces.
type AccessCatalog struct{ catalog store.AccessCatalogStore }

func NewAccessCatalog(st store.Store) *AccessCatalog {
	return &AccessCatalog{catalog: st.AccessCatalog()}
}
func (s *AccessCatalog) List(ctx context.Context, q string, offset, limit int) ([]store.PublicCatalogEntry, error) {
	return s.catalog.List(ctx, q, offset, limit)
}
func (s *AccessCatalog) Configure(ctx context.Context, id, actor string, version int64, c store.CatalogConfiguration) (store.CatalogConfiguration, error) {
	return s.catalog.Put(ctx, id, actor, version, c)
}
func (s *AccessCatalog) Configuration(ctx context.Context, id string) (store.CatalogConfiguration, error) {
	return s.catalog.Get(ctx, id)
}
