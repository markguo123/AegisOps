package executionworker

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/scanread"
)

type scanTestTransport func(*http.Request) (*http.Response, error)

func (f scanTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestScanPaginationAndBudget(t *testing.T) {
	var count atomic.Uint64
	calls := 0
	transport := scanReadTransport{target: scanread.Target{ClusterID: "cluster", Tool: "scan_cluster", Query: scanread.Query{Namespace: "team"}, Allowed: []string{"/pods"}}, count: &count, pods: &scanPodUIDs{values: map[string]string{}}, next: scanTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Query().Get("limit") != "200" {
			t.Fatal("unbounded list")
		}
		cursor, name := "next", "first"
		if r.URL.Query().Get("continue") == "next" {
			cursor, name = "", "second"
		}
		body := fmt.Sprintf(`{"apiVersion":"v1","kind":"PodList","metadata":{"continue":%q},"items":[{"metadata":{"namespace":"team","name":%q,"uid":%q}}]}`, cursor, name, name+"-uid")
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	req, _ := http.NewRequest("GET", "https://gateway/gateway/v1/clusters/cluster/api/v1/namespaces/team/pods?resourceVersion=0", nil)
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	if calls != 2 || count.Load() != 2 || !strings.Contains(string(data), "second") || transport.pods.values["team/first"] != "first-uid" {
		t.Fatalf("pagination or UID lost calls=%d %s", calls, data)
	}
	count.Store(scanread.MaxRequests)
	if _, err := transport.RoundTrip(req); err == nil || calls != 2 {
		t.Fatal("request budget bypassed")
	}
	req.URL.Path = "/gateway/v1/clusters/cluster/api/v1/namespaces/other/pods"
	if _, err := transport.RoundTrip(req); err == nil || calls != 2 {
		t.Fatal("cross namespace request forwarded")
	}
}
