package agentruntime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

func TestRemoteResourceComposition(t *testing.T) {
	for _, mode := range []string{"pvc", "pv", "mismatch", "related-denied", "owner", "owner-partial"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			results := map[string]tools.ToolResult{}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					var body struct {
						Spec struct {
							Tool      string `json:"toolName"`
							Arguments struct {
								Query ktools.RemoteReadQuery `json:"readQuery"`
							} `json:"arguments"`
						} `json:"executionSpec"`
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil {
						t.Error("bad proposal")
					}
					calls++
					q := body.Spec.Arguments.Query
					if mode == "related-denied" && q.Kind == "PersistentVolume" {
						w.WriteHeader(403)
						fmt.Fprint(w, `{"error":{"code":"PERMISSION_DENIED"}}`)
						return
					}
					result := tools.ToolResult{}
					switch q.Kind {
					case "PersistentVolumeClaim":
						result.Data = map[string]any{"kind": q.Kind, "uid": "claim-uid", "namespace": "prod", "name": "claim", "volumeName": "volume", "partial": true}
					case "PersistentVolume":
						uid := "claim-uid"
						if mode == "mismatch" {
							uid = "old-claim"
						}
						result.Data = map[string]any{"kind": q.Kind, "uid": "volume-uid", "name": "volume", "claim": map[string]any{"namespace": "prod", "name": "claim", "uid": uid}}
					case "Pod":
						result.Data = map[string]any{"items": []any{map[string]any{"name": "owned", "uid": "pod-uid", "ownerReferences": []any{map[string]any{"kind": "ReplicaSet", "uid": "rs-uid", "controller": true}}}, map[string]any{"name": "unrelated", "ownerReferences": []any{map[string]any{"kind": "ReplicaSet", "uid": "wrong", "controller": true}}}}, "hasMore": false}
					case "ReplicaSet":
						result.Data = map[string]any{"items": []any{map[string]any{"uid": "rs-uid", "ownerReferences": []any{map[string]any{"kind": "Deployment", "uid": "deployment-uid", "controller": true}}}}, "hasMore": mode == "owner-partial"}
					default:
						t.Error(q.Kind)
					}
					id := fmt.Sprintf("execution-%d", calls)
					results[id] = result
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"executionId": id, "status": "approved", "specDigest": "bound"}})
					return
				}
				id := r.URL.Path[len("/internal/v1/runs/run/executions/"):]
				result, ok := results[id]
				if !ok {
					t.Error("unknown result")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"status": "succeeded", "specDigest": "bound", "revision": 2, "result": map[string]any{"summary": map[string]any{"confirmed": true, "resourceResult": result}}}})
			}))
			defer server.Close()
			api, err := controlclient.New(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			tool := remoteResourceTool{engine: &GeneralEngine{API: api}, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 1}, namespace: "prod", name: "get_resource", kinds: ktools.RemoteReadKinds(false, func(string) bool { return false }), disabled: func(string) bool { return false }}
			raw := `{"kind":"PersistentVolumeClaim","namespace":"prod","name":"claim"}`
			if mode == "pv" {
				raw = `{"kind":"PersistentVolume","name":"volume"}`
			}
			if mode == "owner" || mode == "owner-partial" {
				tool.name = "list_resources"
				tool.kinds = ktools.RemoteReadKinds(true, tool.disabled)
				raw = `{"kind":"Pod","namespace":"prod","ownerKind":"Deployment","ownerUID":"deployment-uid"}`
			}
			result, err := tool.Execute(tools.WithToolCallID(t.Context(), "call"), json.RawMessage(raw))
			if err != nil {
				t.Fatal(err)
			}
			data, ok := result.Data.(map[string]any)
			if !ok {
				t.Fatal(result)
			}
			if mode == "owner" || mode == "owner-partial" {
				items, _ := data["items"].([]any)
				if len(items) != 1 || items[0].(map[string]any)["name"] != "owned" {
					t.Fatalf("incorrect ownership: %+v", data)
				}
				if mode == "owner-partial" && data["incomplete"] != true {
					t.Fatal("incomplete ReplicaSet page hidden")
				}
			} else if mode == "related-denied" {
				if data["partial"] != true || data["uid"] != "claim-uid" {
					t.Fatal(data)
				}
			} else if data["reciprocalBindingConfirmed"] != (mode != "mismatch") {
				t.Fatal(data)
			}
			if calls != 2 {
				t.Fatalf("expected two independently bound reads, got %d", calls)
			}
		})
	}
}

func TestRemoteResourceProductionCatalog(t *testing.T) {
	for _, disabledName := range []string{"", "get_resource", "get_pod", "get_resources", "get_pods", "get_configmaps", "get_previous_logs"} {
		t.Run(disabledName, func(t *testing.T) {
			reg := tools.NewRegistry()
			disabled := func(s string) bool { return s == disabledName }
			if err := registerRemoteResourceTools(reg, &GeneralEngine{}, controlclient.RunClaim{}, "prod", nil, disabled); err != nil {
				t.Fatal(err)
			}
			for _, legacy := range []string{"get_pod", "get_pods", "get_deployment", "get_previous_logs", "get_node_usage"} {
				if _, ok := reg.Lookup(legacy); ok {
					t.Fatal("legacy model entry", legacy)
				}
			}
			get, exists := reg.Lookup("get_resource")
			if exists != (disabledName != "get_resource") {
				t.Fatal("canonical disable ignored")
			}
			if exists {
				schema, _ := json.Marshal(get.InputSchema())
				var wire struct {
					Properties map[string]struct{ Enum []string }
				}
				_ = json.Unmarshal(schema, &wire)
				kinds := wire.Properties["kind"].Enum
				if len(kinds) == 0 {
					t.Fatal("empty catalog")
				}
				hasPod := false
				for _, kind := range kinds {
					if kind == "Pod" {
						hasPod = true
					}
					if kind == "Secret" || kind == "ReplicaSet" || kind == "Namespace" || kind == "EndpointSlice" {
						t.Fatal("unapproved detail kind", kind)
					}
				}
				if hasPod == (disabledName == "get_pod") {
					t.Fatal("legacy Pod switch ignored")
				}
			}
		})
	}
}
