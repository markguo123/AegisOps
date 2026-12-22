package server

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"strings"
	"testing"
)

func TestAccessCatalogHTTP(t *testing.T) {
	c := newClusterServer(t, nil)
	ctx := context.Background()
	if err := c.store.Clusters().Create(ctx, &store.Cluster{ID: "private-id", Name: "private-name", Server: "https://private-address"}); err != nil {
		t.Fatal(err)
	}
	resp, raw := c.do(t, "GET", "/api/v1/access-catalog", "", "")
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated: %d %s", resp.StatusCode, raw)
	}
	token := c.adminToken(t)
	resp, raw = c.do(t, "GET", "/api/v1/access-catalog", token, "")
	if resp.StatusCode != 200 || !strings.Contains(raw, `"data":[]`) {
		t.Fatalf("hidden default: %d %s", resp.StatusCode, raw)
	}
	for _, body := range []string{`{"enabled":true,"name":"Public"}`, `{"expectedVersion":0,"name":"Public","clusterId":"injected"}`, `{"expectedVersion":0} {}`, `{"expectedVersion":-1}`, `{"expectedVersion":0,"enabled":true}`} {
		resp, raw = c.do(t, "PUT", "/api/v1/clusters/private-id/access-catalog", token, body)
		if resp.StatusCode != 400 {
			t.Fatalf("invalid body %s: %d %s", body, resp.StatusCode, raw)
		}
	}
	body := `{"expectedVersion":0,"enabled":true,"name":"Public","environment":"test"}`
	resp, raw = c.do(t, "PUT", "/api/v1/clusters/private-id/access-catalog", token, body)
	if resp.StatusCode != 200 {
		t.Fatalf("configure: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "PUT", "/api/v1/clusters/private-id/access-catalog", token, body)
	if resp.StatusCode != 409 {
		t.Fatalf("stale version: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "GET", "/api/v1/access-catalog?q=Public&limit=1", token, "")
	if resp.StatusCode != 200 || !strings.Contains(raw, "Public") {
		t.Fatalf("discovery: %d %s", resp.StatusCode, raw)
	}
	for _, secret := range []string{"private-id", "private-name", "private-address", "clusterId", "enabled"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("discovery leaked %s: %s", secret, raw)
		}
	}
	for _, query := range []string{"limit=101", "offset=-1", "limit=oops"} {
		resp, raw = c.do(t, "GET", "/api/v1/access-catalog?"+query, token, "")
		if resp.StatusCode != 400 {
			t.Fatalf("pagination: %d %s", resp.StatusCode, raw)
		}
	}
}
