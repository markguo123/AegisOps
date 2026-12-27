package executionworker

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestDeploymentDispatcherUsesBoundGateway(t *testing.T) {
	const path = "/gateway/v1/clusters/cluster/apis/apps/v1/namespaces/team/deployments/web"
	var methods []string
	one := int32(1)
	deployment := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "team", UID: "uid", ResourceVersion: "42", Generation: 1},
		Spec: appsv1.DeploymentSpec{Replicas: &one}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.URL.Path != path || r.Header.Get("X-AegisOps-Lease-ID") != "lease" ||
			r.Header.Get("X-AegisOps-Execution-ID") != "execution" ||
			r.Header.Get("X-AegisOps-Permit-ID") != "permit" ||
			r.Header.Get("X-AegisOps-Dispatch-ID") != "dispatch" ||
			r.Header.Get("X-AegisOps-Claim-Generation") != "2" ||
			r.Header.Get("X-AegisOps-Spec-Digest") != "digest" {
			t.Error("request did not carry a fixed Deployment target and execution binding")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPut {
			var update appsv1.Deployment
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil || update.UID != "uid" ||
				update.ResourceVersion != "42" || update.Spec.Replicas == nil || *update.Spec.Replicas != 3 {
				t.Error("worker lost Deployment preconditions or approved replica count")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			deployment = update
			deployment.ResourceVersion = "43"
			deployment.Generation = 2
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(deployment)
	}))
	defer server.Close()
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	dispatcher := ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		return &rest.Config{Host: server.URL, TLSClientConfig: rest.TLSClientConfig{CAData: bundle}}, nil
	}}
	claim := store.CanonicalExecutionClaim{ExecutionSpec: store.ExecutionSpec{
		ExecutionID: "execution", ExecutorType: "cluster_tool", ToolName: "scale_deployment", ToolVersion: "1", SpecDigest: "digest",
		Arguments: `{"replicas":3}`,
		Target:    `{"clusterId":"cluster","namespace":"team","kind":"Deployment","group":"apps","resource":"deployments","name":"web","uid":"uid","resourceVersion":"42"}`,
	}, Fence: store.ExecutionFence{Generation: 2}}
	permit := store.ExecutionPermit{ExecutionID: "execution", PermitID: "permit", TargetLeaseRef: "lease", DispatchID: "dispatch",
		ClaimGeneration: 2, SpecDigest: "digest", ConsumedAt: sql.NullTime{Time: time.Now(), Valid: true}}
	outcome, err := dispatcher.Dispatch(context.Background(), DispatchRequest{Claim: claim, Permit: permit})
	if err != nil || !outcome.Confirmed || outcome.Goal != GoalMet ||
		!slices.Equal(methods, []string{http.MethodGet, http.MethodPut, http.MethodGet}) {
		t.Fatalf("bound scale failed: outcome=%+v methods=%v error=%v", outcome, methods, err)
	}
	claim.ExecutionSpec.ToolName = "get_deployment"
	claim.ExecutionSpec.Arguments = "{}"
	claim.ExecutionSpec.Target = strings.Replace(claim.ExecutionSpec.Target, `,"resourceVersion":"42"`, "", 1)
	methods = nil
	outcome, err = dispatcher.Dispatch(context.Background(), DispatchRequest{Claim: claim, Permit: permit})
	if err != nil || !outcome.Confirmed || outcome.Goal != GoalMet || !slices.Equal(methods, []string{http.MethodGet}) {
		t.Fatalf("bound read failed: outcome=%+v methods=%v error=%v", outcome, methods, err)
	}
}
