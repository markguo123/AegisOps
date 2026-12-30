package agentruntime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

func TestOptionalNodeUsagePreservesPrimary(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprint(denied), func(t *testing.T) {
			calls := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					calls++
					var request struct {
						Spec struct {
							Tool string `json:"toolName"`
						} `json:"executionSpec"`
					}
					if json.NewDecoder(r.Body).Decode(&request) != nil {
						t.Error("invalid request")
					}
					if request.Spec.Tool == "node_metrics" && denied {
						w.WriteHeader(403)
						fmt.Fprint(w, `{"error":{"code":"PERMISSION_DENIED"}}`)
						return
					}
					fmt.Fprintf(w, `{"data":{"executionId":%q,"status":"approved","specDigest":"bound"}}`, request.Spec.Tool)
					return
				}
				data := map[string]any{"kind": "Node", "name": "node", "uid": "node-uid"}
				if strings.HasSuffix(r.URL.Path, "node_metrics") {
					data = map[string]any{"kind": "NodeUsageList", "items": []any{map[string]any{"name": "node", "cpuMillicores": 100}}}
				}
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"status": "succeeded", "specDigest": "bound", "revision": 2, "result": map[string]any{"summary": map[string]any{"confirmed": true, "resourceResult": tools.ToolResult{Data: data}}}}})
			}))
			defer server.Close()
			api, err := controlclient.New(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			tool := remoteResourceTool{engine: &GeneralEngine{API: api}, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 1}, name: "get_resource", kinds: ktools.RemoteReadKinds(false, func(string) bool { return false }), disabled: func(string) bool { return false }}
			result, err := tool.Execute(tools.WithToolCallID(t.Context(), "node-call"), json.RawMessage(`{"kind":"Node","name":"node","includeUsage":true}`))
			if err != nil {
				t.Fatal(err)
			}
			data := result.Data.(map[string]any)
			if calls != 2 || data["uid"] != "node-uid" || !tools.Present(result).Ok {
				t.Fatalf("primary lost %+v", result)
			}
			if denied && data["usageUnavailable"] != true || !denied && data["usage"] == nil {
				t.Fatalf("usage state missing %+v", data)
			}
		})
	}
}
