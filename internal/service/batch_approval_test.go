package service

import (
	"reflect"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/agent"
)

func TestBatchApprovalInteractionRetainsToolCallIDs(t *testing.T) {
	req := agent.ApprovalRequest{ToolCallIDs: []string{"call-1", "call-2"}}
	interaction := interactionFromPlan(req)
	req.ToolCallIDs[0] = "changed"
	if !reflect.DeepEqual(interaction.ToolCallIDs, []string{"call-1", "call-2"}) {
		t.Fatalf("unexpected approval bindings: %v", interaction.ToolCallIDs)
	}
}
