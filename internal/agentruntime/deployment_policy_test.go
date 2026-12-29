package agentruntime

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
)

func TestDeploymentDisabledReadBeforeProposal(t *testing.T) {
	engine := &GeneralEngine{}
	for _, checkpoint := range []controlclient.RunCheckpoint{
		{},
		{Cursor: 1, State: json.RawMessage(`{"namespace":"default","name":"web","replicas":2}`)},
	} {
		message, progress, err := engine.deployment(context.Background(), nil, controlclient.RunClaim{},
			checkpoint, "scale web", "", false, true, false)
		if err != nil || message != deploymentReadDisabled || progress.Cursor != checkpoint.Cursor || progress.Waiting {
			t.Fatalf("cursor %d: message %q, progress %+v, error %v", checkpoint.Cursor, message, progress, err)
		}
	}
}
