package scanread

import "testing"

func TestAggregateRequestBoundary(t *testing.T) {
	target := Target{ClusterID: "cluster", Tool: "scan_cluster", Query: Query{Namespace: "team"}, Allowed: []string{"/pods", "/events", "/secrets", "apps/deployments", "/pods/log"}}
	for _, tc := range []struct {
		method, uri string
		allow       bool
	}{
		{"GET", "/version", true},
		{"GET", "/api/v1/namespaces/team/pods?limit=200&resourceVersion=0&continue=next", true},
		{"GET", "/api/v1/namespaces/team/events?fieldSelector=involvedObject.uid%3Duid", true},
		{"GET", "/api/v1/namespaces/team/secrets?limit=200", true},
		{"GET", "/api/v1/namespaces/team/secrets/private", false},
		{"GET", "/api/v1/namespaces/other/pods", false},
		{"GET", "/api/v1/pods", false},
		{"GET", "/api/v1/nodes", false},
		{"POST", "/api/v1/namespaces/team/pods", false},
		{"GET", "/api/v1/namespaces/team/pods/p/exec", false},
		{"GET", "/api/v1/namespaces/team/pods?watch=true", false},
		{"GET", "/api/v1/namespaces/team/pods?limit=200&limit=500", false},
		{"GET", "/api/v1/namespaces/team/pods?limit=501", false},
		{"GET", "/api/v1/namespaces/team/pods/p/log?container=app&limitBytes=65536&previous=true", true},
		{"GET", "/api/v1/namespaces/team/pods/p/log?container=app&limitBytes=65536&follow=true", false},
		{"GET", "/api/v1/namespaces/team/pods/p/log?container=app", false},
	} {
		t.Run(tc.method+tc.uri, func(t *testing.T) {
			_, _, err := target.RequestTarget(tc.method, tc.uri)
			if (err == nil) != tc.allow {
				t.Fatalf("allow=%t error=%v", tc.allow, err)
			}
		})
	}
}

func TestAggregateQueryNormalization(t *testing.T) {
	q, err := (Query{}).Normalize("scan_cluster", "team")
	if err != nil || q.Namespace != "team" {
		t.Fatal(q, err)
	}
	for _, q := range []Query{{Kind: "Secret", Namespace: "team", Name: "s"}, {Kind: "Node", Namespace: "team", Name: "n"}, {Kind: "Pod", Name: "p"}} {
		if _, err := q.Normalize("diagnose_resource", ""); err == nil {
			t.Fatal("invalid query accepted", q)
		}
	}
}
