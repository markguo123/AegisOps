package agentruntime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestPodDiscoveryPreservesSameNameCandidates(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/runs/run/executions":
			var request struct {
				Spec struct {
					Tool string `json:"toolName"`
					Args struct {
						Namespace string `json:"namespace"`
					} `json:"arguments"`
				} `json:"executionSpec"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Spec.Tool != "get_pods" ||
				(request.Spec.Args.Namespace != "prod" && request.Spec.Args.Namespace != "staging") {
				t.Errorf("candidate proposal outside coverage or unexpected exact read: %+v, %v", request, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"executionId": request.Spec.Args.Namespace, "status": "approved", "specDigest": "bound",
			}})
		default:
			namespace := strings.TrimPrefix(r.URL.Path, "/internal/v1/runs/run/executions/")
			if namespace != "prod" && namespace != "staging" {
				t.Errorf("unexpected request %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"status": "succeeded", "specDigest": "bound", "revision": 1, "result": map[string]any{
					"summary": map[string]any{"confirmed": true, "podCandidates": map[string]any{
						"items": []map[string]string{{"namespace": namespace, "name": "api", "match": "exact"}},
					}},
				},
			}})
		}
	}))
	defer api.Close()
	client, err := controlclient.New(api.URL, api.Client())
	if err != nil {
		t.Fatal(err)
	}
	tool := podReadTool{engine: &GeneralEngine{API: client}, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 1},
		allowCandidates: true, discoveryNamespaces: []string{"prod", "staging"}}
	result, err := tool.Execute(tools.WithToolCallID(t.Context(), "call-pod-discovery"), json.RawMessage(`{"name":"api"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result.Data)
	if err != nil || !strings.Contains(string(raw), `"namespace":"prod"`) ||
		!strings.Contains(string(raw), `"namespace":"staging"`) || !strings.Contains(string(raw), `"incomplete":false`) {
		t.Fatalf("same-name candidates missing: %s, %v", raw, err)
	}
}
