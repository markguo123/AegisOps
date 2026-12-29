package gatewayresolver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBoundPodListRejectsOutOfContractRequests(t *testing.T) {
	for _, path := range []string{
		"/api/v1/pods?limit=200",
		"/api/v1/pods?limit=100&watch=true",
		"/api/v1/namespaces/prod/pods",
		"/api/v1/namespaces/prod/pods?limit=101",
		"/api/v1/namespaces/prod/pods?limit=100&continue=page",
		"/api/v1/namespaces/prod/pods?limit=100&watch=true",
		"/api/v1/namespaces/prod/pods?limit=100&labelSelector=app",
		"/api/v1/namespaces/prod/pods/app?limit=100",
		"/api/v1/namespaces/prod/secrets?limit=100",
		"/api/v1/namespaces/prod/events?limit=100&continue=page",
		"/api/v1/events?limit=100",
		"/api/v1/namespaces/prod/events?limit=200",
		"/api/v1/namespaces/prod/events?fieldSelector=involvedObject.name%3Dapi&limit=100",
		"/api/v1/namespaces/prod/events?fieldSelector=involvedObject.uid%3Dpod-uid&limit=100&watch=true",
		"/api/v1/namespaces/prod/events?fieldSelector=involvedObject.uid%3Dpod-uid&fieldSelector=involvedObject.uid%3Dother&limit=100",
	} {
		if _, err := (Resolver{}).authorize(t.Context(), Binding{}, httptest.NewRequest(http.MethodGet, path, nil)); !errors.Is(err, ErrDenied) {
			t.Errorf("unexpected admission result for %s: %v", path, err)
		}
	}
}
