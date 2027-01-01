package executionworker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/executor"
	"k8s.io/client-go/rest"
)

// This test executes the installed kubectl against an isolated API fixture.
func TestKubectlBinaryFrozenReads(t *testing.T) {
	binary, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl binary unavailable")
	}
	for _, command := range []string{"kubectl get namespaces -o name", "kubectl get namespace default -o name", "kubectl get pods -n default -o name"} {
		t.Run(command, func(t *testing.T) {
			var mu sync.Mutex
			business := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var data any
				switch r.URL.Path {
				case "/api":
					data = map[string]any{"kind": "APIVersions", "apiVersion": "v1", "versions": []string{"v1"}, "serverAddressByClientCIDRs": []any{}}
				case "/apis":
					data = map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{}}
				case "/api/v1":
					data = map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "v1", "resources": []any{
						map[string]any{"name": "namespaces", "singularName": "namespace", "namespaced": false, "kind": "Namespace", "verbs": []string{"get", "list"}},
						map[string]any{"name": "pods", "singularName": "pod", "namespaced": true, "kind": "Pod", "verbs": []string{"get", "list"}},
					}}
				case "/api/v1/namespaces/default":
					mu.Lock()
					business++
					mu.Unlock()
					data = map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]string{"name": "default"}}
				case "/api/v1/namespaces", "/api/v1/namespaces/default/pods":
					mu.Lock()
					business++
					mu.Unlock()
					kind := "NamespaceList"
					if r.URL.Path != "/api/v1/namespaces" {
						kind = "PodList"
					}
					data = map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]string{"resourceVersion": "1"}, "items": []any{}}
				default:
					t.Errorf("unexpected API request %s", r.URL.RequestURI())
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()
			set, canonical := deriveKubectlRead(t, command)
			runner := executor.NewRunner(executor.Options{TargetID: "fixture", TargetBound: true, RESTConfig: &rest.Config{Host: server.URL}, KubectlBin: binary, RequestCheck: frozenRequestCheck(set)})
			ctx, err := runner.PrepareKubectl(context.Background(), canonical)
			if err != nil {
				t.Fatal(err)
			}
			ctx, err = runner.AuthorizeKubectl(ctx, canonical)
			if err != nil {
				t.Fatal(err)
			}
			result, err := runner.RunKubectl(ctx, canonical)
			if err != nil || result.ExitCode != 0 {
				t.Fatalf("exit=%d err=%v stderr=%s", result.ExitCode, err, result.Stderr)
			}
			mu.Lock()
			defer mu.Unlock()
			if business == 0 {
				t.Fatal("kubectl never reached the resource endpoint")
			}
		})
	}
}
