package executionworker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/store"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

type structuredTransportFunc func(*http.Request) (*http.Response, error)

func (f structuredTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStructuredReadTransportFreezesEveryParameter(t *testing.T) {
	q, err := (ktools.RemoteReadQuery{Kind: "Pod", Namespace: "prod", Limit: 2, LabelSelector: "app=api", PageToken: "next"}).Normalize("list_resources", "")
	if err != nil {
		t.Fatal(err)
	}
	target := ResourceReadTarget{ClusterID: "cluster", Tool: "list_resources", Query: q}
	calls := 0
	transport := resourceReadTransport{target: target, permit: store.ExecutionPermit{}, next: structuredTransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("X-AegisOps-Structured-Read") != "1" {
			t.Error("missing versioned route")
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header)}, nil
	})}
	prefix := "/gateway/v1/clusters/cluster"
	valid := prefix + q.URI("list_resources")
	for _, tc := range []struct {
		method, uri string
		allowed     bool
	}{{"GET", valid, true}, {"POST", valid, false}, {"GET", prefix + "/api/v1/namespaces/other/pods?limit=2", false}, {"GET", prefix + "/api/v1/namespaces/prod/pods?limit=2", false}, {"GET", valid + "&limit=2", false}, {"GET", valid + "&watch=true", false}, {"GET", prefix + "/api/v1/namespaces/prod/secrets", false}, {"GET", prefix + "/api/v1/namespaces/prod/pods/api/exec", false}} {
		req := httptest.NewRequest(tc.method, tc.uri, nil)
		_, err := transport.RoundTrip(req)
		if (err == nil) != tc.allowed {
			t.Fatalf("%s %s: %v", tc.method, tc.uri, err)
		}
	}
	if calls != 1 {
		t.Fatalf("forwarded %d requests", calls)
	}
}

func TestStructuredReadSpecRejectsVersionAndTargetChanges(t *testing.T) {
	q, _ := (ktools.RemoteReadQuery{Kind: "Node", Name: "node"}).Normalize("get_resource", "")
	raw, _ := json.Marshal(ResourceReadTarget{ClusterID: "cluster", Tool: "get_resource", Query: q})
	spec := store.ExecutionSpec{ExecutorType: "cluster_tool", ToolName: "get_resource", ToolVersion: "1", Target: string(raw), Arguments: "{}"}
	if _, err := DecodeResourceRead(spec); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*store.ExecutionSpec){func(s *store.ExecutionSpec) { s.ToolVersion = "2" }, func(s *store.ExecutionSpec) { s.Arguments = `{"command":"id"}` }, func(s *store.ExecutionSpec) {
		s.Target = `{"clusterId":"cluster","tool":"get_resource","query":{"kind":"Secret","name":"key","namespace":"prod"}}`
	}, func(s *store.ExecutionSpec) { s.ToolName = "get_logs" }} {
		copy := spec
		mutate(&copy)
		if _, err := DecodeResourceRead(copy); err == nil {
			t.Fatal("invalid spec accepted")
		}
	}
}

func TestStructuredReadCursorRemainsOpaqueMetadata(t *testing.T) {
	result := makeResult("dispatch", Outcome{Confirmed: true, Goal: GoalMet, NextPageToken: "next-page"}, nil)
	var summary struct {
		Cursor string `json:"nextPageCursor"`
	}
	if json.Unmarshal([]byte(result.Summary), &summary) != nil || summary.Cursor != "next-page" {
		t.Fatalf("cursor metadata was changed by egress: %s", result.Summary)
	}
	q := ktools.RemoteReadQuery{Kind: "Pod", Namespace: "prod", Limit: 1, PageToken: "next-page"}
	raw, _ := json.Marshal(ResourceReadTarget{ClusterID: "cluster", Tool: "list_resources", Query: q})
	var target ResourceReadTarget
	if json.Unmarshal([]byte(store.RedactJSONPayload(string(raw))), &target) != nil || target.Query.PageToken != "next-page" {
		t.Fatal("frozen cursor metadata was changed")
	}
}
