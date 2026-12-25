package gatewayresolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// TestClientPodReaderCanExecWebSocketGetRBAC verifies the Gateway Kubernetes
// RBAC preflight for a WebSocket GET pods/exec upgrade: it must send a
// SelfSubjectAccessReview for get pods/exec in the target namespace and pod,
// allow only when the review allows it, and use create for SPDY POST.
func TestClientPodReaderCanExecWebSocketGetRBAC(t *testing.T) {
	var allowed bool
	var reviews []authorizationv1.ResourceAttributes
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var review authorizationv1.SelfSubjectAccessReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if review.Spec.ResourceAttributes == nil {
			http.Error(w, "missing resource attributes", http.StatusBadRequest)
			return
		}
		reviews = append(reviews, *review.Spec.ResourceAttributes)
		w.Header().Set("Content-Type", "application/json")
		review.TypeMeta = metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectAccessReview"}
		review.Status.Allowed = allowed
		_ = json.NewEncoder(w).Encode(&review)
	}))
	defer server.Close()
	config := &rest.Config{Host: server.URL}
	config.ContentType = "application/json"
	config.AcceptContentTypes = "application/json"
	reader := ClientPodReader{}
	ctx := context.Background()

	allowed = true
	ok, err := reader.CanExec(ctx, config, "get", "prod", "api")
	if err != nil || !ok {
		t.Fatalf("allowed WebSocket GET RBAC preflight=%t err=%v", ok, err)
	}
	allowed = false
	ok, err = reader.CanExec(ctx, config, "get", "prod", "api")
	if err != nil || ok {
		t.Fatalf("denied WebSocket GET RBAC preflight=%t err=%v", ok, err)
	}
	if _, err := reader.CanExec(ctx, config, "create", "prod", "api"); err != nil {
		t.Fatalf("SPDY POST RBAC preflight: %v", err)
	}
	if len(reviews) != 3 {
		t.Fatalf("reviews=%d", len(reviews))
	}
	for i, wantVerb := range []string{"get", "get", "create"} {
		got := reviews[i]
		if got.Verb != wantVerb || got.Group != "" || got.Resource != "pods" || got.Subresource != "exec" || got.Namespace != "prod" || got.Name != "api" {
			t.Fatalf("review[%d]=%+v want verb=%s", i, got, wantVerb)
		}
	}
}
