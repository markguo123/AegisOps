package agentruntime

import (
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"strings"
	"testing"
)

func TestLegacyCheckpointWithoutExecutionCannotCreateProposal(t *testing.T) {
	e := &GeneralEngine{}
	for _, state := range []string{`{"namespace":"default","name":"web","replicas":2}`, `{"exec":true}`, `{"command":"kubectl exec -n prod api -- date"}`} {
		message, result, err := e.resumeLegacyDeployment(t.Context(), controlclient.RunClaim{}, controlclient.RunCheckpoint{Cursor: 1, State: json.RawMessage(state)})
		if err != nil || result.Waiting || !strings.Contains(message, "已失效") {
			t.Fatalf("%s: %q %+v %v", state, message, result, err)
		}
	}
	if _, _, err := e.resumeLegacyDeployment(t.Context(), controlclient.RunClaim{}, controlclient.RunCheckpoint{}); err == nil {
		t.Fatal("fresh run entered retired preselection")
	}
}
