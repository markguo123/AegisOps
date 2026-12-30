package agentruntime

import (
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func testPodResourceTool(pod podReadTool) tools.Tool {
	return remoteResourceTool{engine: pod.engine, run: pod.run, name: "get_resource", namespace: pod.namespace, kinds: []string{"Pod"}, disabled: func(string) bool { return false }, pod: pod}
}

func TestPodResourceCatalogRejectsUnsupportedInputs(t *testing.T) {
	tool := testPodResourceTool(podReadTool{}) // Invalid requests must never access API.
	if tool.Name() != "get_resource" {
		t.Fatal(tool.Name())
	}
	for _, raw := range []string{
		`{"kind":"Secret","namespace":"prod","name":"token"}`,
		`{"kind":"Deployment","namespace":"prod","name":"api"}`,
		`{"namespace":"prod","name":"api"}`,
		`{"kind":"Pod","namespace":"prod","name":"api","command":"id"}`,
		`{"kind":"Pod","namespace":"prod","name":"api"} {}`,
		`{"kind":"Pod","namespace":"../prod","name":"api"}`,
	} {
		t.Run(raw, func(t *testing.T) {
			result, err := tool.Execute(t.Context(), json.RawMessage(raw))
			data, ok := result.Data.(map[string]any)
			if err != nil || !ok || data["error"] == nil {
				t.Fatalf("invalid request accepted: %+v, %v", result, err)
			}
		})
	}
	facts, err := tool.(tools.OperationDescriber).OperationFacts(json.RawMessage(`{"kind":"Pod","namespace":"prod","name":"api"}`))
	if err != nil || len(facts.Targets) != 1 || facts.Targets[0].Resource != "/pods" || facts.Targets[0].Namespace != "prod" {
		t.Fatalf("lost resource authorization facts: %+v, %v", facts, err)
	}
}
