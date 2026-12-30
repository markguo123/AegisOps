package controlapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func serveScanReadFixture(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer target-credential" {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/version" {
		fmt.Fprint(w, `{"major":"1","minor":"36","gitVersion":"v1.36.3"}`)
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/apis/metrics.k8s.io/") {
		if strings.HasSuffix(r.URL.Path, "/sample") {
			fmt.Fprint(w, `{"apiVersion":"metrics.k8s.io/v1beta1","kind":"NodeMetrics","metadata":{"name":"sample"},"timestamp":"2026-12-30T00:00:00Z","window":"30s","usage":{"cpu":"100m","memory":"128Mi"}}`)
			return true
		}
		fmt.Fprint(w, `{"apiVersion":"metrics.k8s.io/v1beta1","kind":"NodeMetricsList","items":[{"metadata":{"name":"sample"},"timestamp":"2026-12-30T00:00:00Z","window":"30s","usage":{"cpu":"100m","memory":"128Mi"}}]}`)
		return true
	}
	for _, resource := range scanread.Resources {
		if strings.HasSuffix(r.URL.Path, "/"+resource.Name) {
			if resource.Name == "secrets" {
				fmt.Fprint(w, `{"apiVersion":"v1","kind":"SecretList","items":[{"metadata":{"namespace":"prod","name":"private"},"type":"Opaque","data":{"password":"c2Nhbi1zZWNyZXQtdmFsdWU="}}]}`)
				return true
			}
			// Existing structured fixtures exercise real Pod and workload pages.
			if strings.Contains(" pods services deployments statefulsets daemonsets nodes persistentvolumeclaims persistentvolumes configmaps endpointslices ", " "+resource.Name+" ") {
				return false
			}
			kinds := map[string]string{"replicasets": "ReplicaSet", "events": "Event", "namespaces": "Namespace", "endpoints": "Endpoints", "jobs": "Job", "cronjobs": "CronJob", "storageclasses": "StorageClass", "volumeattachments": "VolumeAttachment", "ingresses": "Ingress", "networkpolicies": "NetworkPolicy", "horizontalpodautoscalers": "HorizontalPodAutoscaler", "poddisruptionbudgets": "PodDisruptionBudget", "roles": "Role", "rolebindings": "RoleBinding", "clusterroles": "ClusterRole", "clusterrolebindings": "ClusterRoleBinding"}
			version := resource.Version
			if resource.Group != "" {
				version = resource.Group + "/" + version
			}
			json.NewEncoder(w).Encode(map[string]any{"apiVersion": version, "kind": kinds[resource.Name] + "List", "items": []any{}})
			return true
		}
	}
	return false
}

func testNamespaceScanRead(t *testing.T, db store.Store, api *controlclient.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	sess, err := db.Sessions().Get(ctx, "session")
	if err != nil {
		t.Fatal(err)
	}
	sess.Namespace = "prod"
	sess.Coverage = json.RawMessage(`{"version":1,"clusterId":"cluster","targets":[{"ClusterID":"cluster","Namespace":"prod","Actions":["read"]}]}`)
	if err := db.Sessions().Update(ctx, sess); err != nil {
		t.Fatal(err)
	}
	p, err := api.ProposeScanRead(ctx, rand.Text(), "run", 1, rand.Text(), "scan_cluster", scanread.Query{})
	if err != nil {
		t.Fatal("namespace-only scan rejected", err)
	}
	for {
		view, err := api.ReadRunExecution(ctx, rand.Text(), "run", 1, p)
		if err != nil {
			t.Fatal(err)
		}
		if view.Result != nil {
			if view.Status != "succeeded" || !strings.Contains(string(view.Result.Summary), `"partial":true`) {
				t.Fatalf("missing partial namespace scan %s", view.Result.Summary)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	for _, q := range []scanread.Query{{Kind: "Node", Name: "sample"}, {Kind: "Pod", Namespace: "other", Name: "sample"}} {
		if _, err := api.ProposeScanRead(ctx, rand.Text(), "run", 1, rand.Text(), "diagnose_resource", q); err == nil {
			t.Fatal("scope expansion accepted", q)
		}
	}
}

func testScanReadChain(t *testing.T, api *controlclient.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	scanRuns := 0
	for _, tc := range []struct {
		tool string
		q    scanread.Query
	}{
		{"scan_cluster", scanread.Query{Namespace: "prod"}},
		{"scan_cluster", scanread.Query{Namespace: "prod"}},
		{"diagnose_resource", scanread.Query{Kind: "Pod", Namespace: "prod", Name: "sample"}},
		{"diagnose_resource", scanread.Query{Kind: "Deployment", Namespace: "prod", Name: "sample"}},
		{"diagnose_resource", scanread.Query{Kind: "Node", Name: "sample"}},
		{"node_metrics", scanread.Query{Name: "sample"}},
	} {
		t.Run("aggregate-"+tc.tool+tc.q.Kind, func(t *testing.T) {
			if tc.tool == "scan_cluster" {
				scanRuns++
			}
			p, err := api.ProposeScanRead(ctx, rand.Text(), "run", 1, rand.Text(), tc.tool, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if p.ApprovalID != "" {
				t.Fatal("read-only scan requested approval")
			}
			for {
				view, err := api.ReadRunExecution(ctx, rand.Text(), "run", 1, p)
				if err != nil {
					t.Fatal(err)
				}
				if view.Result != nil {
					if view.Status != "succeeded" {
						t.Fatalf("aggregate failed %s: %s", view.Status, view.Result.Summary)
					}
					var receipt struct {
						Result struct{ Data map[string]any } `json:"resourceResult"`
					}
					if json.Unmarshal(view.Result.Summary, &receipt) != nil || receipt.Result.Data["gatewayReadRequests"] == nil {
						t.Fatalf("missing metering: %s", view.Result.Summary)
					}
					if tc.tool == "scan_cluster" && scanRuns == 2 && receipt.Result.Data["historyAvailable"] != true {
						t.Fatalf("persisted history baseline missing: %s", view.Result.Summary)
					}
					if strings.Contains(string(view.Result.Summary), "scan-secret-value") || strings.Contains(string(view.Result.Summary), "c2Nhbi1zZWNyZXQtdmFsdWU=") {
						t.Fatal("secret value escaped Gateway")
					}
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
	}
	for _, q := range []scanread.Query{{Namespace: "other", Kind: "Secret", Name: "private"}, {Kind: "Pod", Name: "sample"}} {
		if _, err := api.ProposeScanRead(ctx, rand.Text(), "run", 1, rand.Text(), "diagnose_resource", q); err == nil {
			t.Fatal("invalid diagnosis accepted")
		}
	}
}
