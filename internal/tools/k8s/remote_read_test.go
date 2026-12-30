package k8s

import (
	"testing"
)

func TestRemoteReadQueryBoundsAndDisableCompatibility(t *testing.T) {
	if len(RemoteReadKinds(false, func(string) bool { return false })) != 9 || len(RemoteReadKinds(true, func(string) bool { return false })) != 10 {
		t.Fatal("catalog differs from contract 17")
	}
	for _, kind := range RemoteReadKinds(true, func(string) bool { return false }) {
		q := RemoteReadQuery{Kind: kind, Namespace: "prod", Limit: 2}
		if kind == "Node" || kind == "PersistentVolume" {
			q.Namespace = ""
		}
		normalized, err := q.Normalize("list_resources", "")
		if err != nil {
			t.Fatal(kind, err)
		}
		again, err := normalized.Normalize("list_resources", "")
		if err != nil || again != normalized {
			t.Fatal("non-idempotent query", kind)
		}
		if _, err := (RemoteReadQuery{Kind: kind, Namespace: q.Namespace, Limit: 201}).Normalize("list_resources", ""); err == nil {
			t.Fatal("unbounded page accepted", kind)
		}
	}
	for _, tc := range []struct{ kind, key, tool string }{{"Pod", "get_pod", "get_resource"}, {"Pod", "get_pods", "list_resources"}, {"Deployment", "get_deployment", "get_resource"}, {"Node", "get_nodes", "list_resources"}, {"ConfigMap", "get_configmaps", "list_resources"}, {"EndpointSlice", "get_endpointslices", "list_resources"}, {"PersistentVolume", "get_pv", "get_resource"}, {"PersistentVolumeClaim", "get_pvc", "get_resource"}, {"Service", "get_service", "get_resource"}, {"StatefulSet", "get_statefulset", "get_resource"}, {"DaemonSet", "get_daemonset", "get_resource"}} {
		q := RemoteReadQuery{Kind: tc.kind}
		if !q.Disabled(tc.tool, func(key string) bool { return key == tc.key }) {
			t.Fatal("legacy disable ignored", tc)
		}
	}
	q := RemoteReadQuery{Kind: "EndpointSlice", Namespace: "prod", Service: "api", Limit: 2}
	q, err := q.Normalize("list_resources", "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := q.Normalize("list_resources", "")
	if err != nil || again != q || q.LabelSelector != "kubernetes.io/service-name=api" {
		t.Fatal("service selector not frozen", q, again, err)
	}
}

func TestRemoteReadPageBudgetKeepsIncompleteEvidence(t *testing.T) {
	source := &pageStub{Reader: testReader()}
	result, next, err := ExecuteRemoteRead(t.Context(), source, "list_resources", RemoteReadQuery{Kind: "Pod", Namespace: "prod", Limit: 1, Page: 49})
	if err != nil {
		t.Fatal(err)
	}
	data := result.Data.(map[string]any)
	if next != "" || data["pageBudgetExceeded"] != true || data["incomplete"] != true || data["hasMore"] != true || data["count"] != 1 {
		t.Fatalf("page budget hid source evidence: %+v next=%q", data, next)
	}
}
