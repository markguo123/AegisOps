package agentruntime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
)

func TestPodExecSuspendsAndResumesWithoutAnotherProposal(t *testing.T) {
	var saved deploymentState
	proposals := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/runs/run/executions":
			proposals++
			if proposals == 1 {
				_, _ = w.Write([]byte(`{"data":{"executionId":"observe","specDigest":"observed","status":"approved"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"executionId":"exec","specDigest":"bound","approvalId":"approval-exec","status":"pending_approval"}}`))
		case "/internal/v1/runs/run/checkpoint":
			var req struct {
				State deploymentState `json:"checkpoint"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State.ApprovalID != "approval-exec" || req.State.Write == nil {
				t.Errorf("invalid confirmation checkpoint: %+v, %v", req, err)
			}
			saved = req.State
			_, _ = w.Write([]byte(`{"data":{"status":"waiting","cursor":2,"revision":1}}`))
		case "/internal/v1/runs/run/executions/exec":
			if r.URL.Query().Get("claimGeneration") != "2" {
				t.Errorf("result requested before resuming: %s", r.URL)
			}
			_, _ = w.Write([]byte(`{"data":{"status":"succeeded","revision":3,"specDigest":"bound","result":{"summary":{"confirmed":true,"exitCode":0,"stdout":"process list"}}}}`))
		case "/internal/v1/runs/run/executions/observe":
			_, _ = w.Write([]byte(`{"data":{"status":"succeeded","revision":2,"specDigest":"observed","result":{"summary":{"confirmed":true,"observationId":"fact"}}}}`))
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := controlclient.New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	engine := &GeneralEngine{API: client}
	run := controlclient.RunClaim{RunID: "run", ClaimGeneration: 1}
	command := "kubectl exec -n prod api -- ps -ef"
	_, waiting, err := engine.runPodExec(t.Context(), run, deploymentState{Command: command}, Result{Cursor: 1}, true)
	if err != nil || !waiting.Waiting || waiting.Cursor != 2 || saved.Command != "" || !saved.Exec {
		t.Fatalf("not suspended: %+v, %v", waiting, err)
	}
	run.ClaimGeneration = 2
	message, resumed, err := engine.runPodExec(t.Context(), run, saved, Result{Cursor: 2}, true)
	if err != nil || resumed.Waiting || !strings.Contains(message, "process list") || proposals != 2 {
		t.Fatalf("invalid recovery: %q %+v proposals=%d, %v", message, resumed, proposals, err)
	}
}

func TestOldUnboundPodExecCheckpointDoesNotCreateAnObservation(t *testing.T) {
	e := &GeneralEngine{}
	state, _ := json.Marshal(deploymentState{Command: "kubectl exec -n prod api -- ps -ef"})
	message, result, err := e.deployment(t.Context(), nil, controlclient.RunClaim{RunID: "run", ClaimGeneration: 2}, controlclient.RunCheckpoint{Cursor: 1, State: state}, "", "", true, true, true)
	if err != nil || result.Waiting || !strings.Contains(message, "已失效") {
		t.Fatalf("old command was replayed: %q %+v %v", message, result, err)
	}
}
