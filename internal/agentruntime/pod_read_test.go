package agentruntime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestRemotePodToolReportsConfirmedObservation(t *testing.T) {
	for _, tc := range []struct {
		name, receipt string
		found         bool
	}{
		{"missing", `{"data":{"status":"failed","specDigest":"bound","revision":2,"result":{"summary":{"confirmed":true,"objectStatus":{"found":false}}}}}`, false},
		{"diagnostic", `{"data":{"status":"succeeded","specDigest":"bound","revision":2,"result":{"summary":{"confirmed":true,"objectStatus":{"found":true,"uid":"pod-uid","phase":"Running","podDiagnostic":{"ready":false,"restartCount":4}}}}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRemotePodTool(t, tc.receipt, tc.found)
		})
	}
}

func testRemotePodTool(t *testing.T, receipt string, found bool) {
	t.Helper()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/runs/run/executions":
			var proposal struct {
				Generation int64 `json:"claimGeneration"`
				Spec       struct {
					Tool string `json:"toolName"`
					Args struct {
						namedTarget
						ObservationID string `json:"observationId"`
					} `json:"arguments"`
				} `json:"executionSpec"`
			}
			if err := json.NewDecoder(r.Body).Decode(&proposal); err != nil ||
				r.Method != http.MethodPost || proposal.Generation != 5 || (proposal.Spec.Tool != "get_pod" && proposal.Spec.Tool != "get_pods" && proposal.Spec.Tool != "get_events") ||
				proposal.Spec.Args.Namespace != "prod" || proposal.Spec.Args.Name != "api" {
				t.Errorf("invalid Pod proposal: %+v, %v", proposal, err)
			}
			if proposal.Spec.Tool == "get_events" {
				if !found || proposal.Spec.Args.ObservationID != "pod-read" {
					t.Error("event lookup lost its Pod observation binding")
				}
				_, _ = w.Write([]byte(`{"data":{"executionId":"pod-events","status":"approved","specDigest":"bound-events"}}`))
				return
			}
			if proposal.Spec.Tool == "get_pods" {
				if found {
					t.Error("exact match must not trigger a list")
				}
				_, _ = w.Write([]byte(`{"data":{"executionId":"pod-list","status":"approved","specDigest":"bound-list"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"executionId":"pod-read","status":"approved","specDigest":"bound"}}`))
		case "/internal/v1/runs/run/executions/pod-read":
			if r.Method != http.MethodGet || r.URL.Query().Get("claimGeneration") != "5" {
				t.Errorf("incorrect result binding: %s %s", r.Method, r.URL)
			}
			_, _ = w.Write([]byte(receipt))
		case "/internal/v1/runs/run/executions/pod-events":
			_, _ = w.Write([]byte(`{"data":{"status":"succeeded","specDigest":"bound-events","revision":2,"result":{"summary":{"confirmed":true,"podEvents":{"items":[{"reason":"BackOff"}],"incomplete":false}}}}}`))
		case "/internal/v1/runs/run/executions/pod-list":
			_, _ = w.Write([]byte(`{"data":{"status":"succeeded","specDigest":"bound-list","revision":2,"result":{"summary":{"confirmed":true,"podCandidates":{"items":[{"name":"api-pod"}],"incomplete":true}}}}}`))
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	client, err := controlclient.New(api.URL, api.Client())
	if err != nil {
		t.Fatal(err)
	}
	tool := testPodResourceTool(podReadTool{engine: &GeneralEngine{API: client}, allowCandidates: true, allowEvents: true, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 5}})
	result, err := tool.Execute(tools.WithToolCallID(t.Context(), "call-pod-read"), json.RawMessage(`{"kind":"Pod","namespace":"prod","name":"api"}`))
	if err != nil {
		t.Fatal(err)
	}
	data, ok := result.Data.(map[string]any)
	if !ok || data["found"] != found || data["name"] != "api" {
		t.Fatalf("unexpected Pod result: %+v", result)
	}
	if found {
		diagnostic, ok := data["pod"].(json.RawMessage)
		if !ok || string(diagnostic) != `{"ready":false,"restartCount":4}` {
			t.Fatalf("missing diagnostic in model tool result: %s", diagnostic)
		}
		if events, ok := data["eventSample"].(json.RawMessage); !ok || string(events) != `{"items":[{"reason":"BackOff"}],"incomplete":false}` {
			t.Fatalf("missing events in model tool result: %s", events)
		}
	} else if got, ok := data["candidates"].(json.RawMessage); !ok || string(got) != `{"items":[{"name":"api-pod"}],"incomplete":true}` {
		t.Fatalf("unexpected fallback candidates: %s", got)
	}
}
