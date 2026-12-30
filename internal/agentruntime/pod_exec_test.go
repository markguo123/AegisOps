package agentruntime

import (
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLegacyPodExecOnlyReadsOriginalExecution(t *testing.T) {
	reads := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/internal/v1/runs/run/executions/exec" {
			t.Errorf("legacy recovery attempted new work: %s %s", r.Method, r.URL)
			w.WriteHeader(403)
			return
		}
		reads++
		w.Write([]byte(`{"data":{"status":"succeeded","revision":3,"specDigest":"bound","result":{"summary":{"confirmed":true,"exitCode":0,"stdout":"process list"}}}}`))
	}))
	defer server.Close()
	api, err := controlclient.New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(deploymentState{Exec: true, ApprovalID: "approval-exec", Write: &controlclient.RunExecutionProposal{ExecutionID: "exec", SpecDigest: "bound", ApprovalID: "approval-exec"}})
	e := &GeneralEngine{API: api}
	for _, generation := range []int64{2, 3} {
		message, result, err := e.resumeLegacyDeployment(t.Context(), controlclient.RunClaim{RunID: "run", ClaimGeneration: generation}, controlclient.RunCheckpoint{Cursor: 2, State: state})
		if err != nil || result.Waiting || !strings.Contains(message, "process list") {
			t.Fatalf("%q %+v %v", message, result, err)
		}
	}
	if reads != 2 {
		t.Fatalf("reads=%d", reads)
	}
}
