package session

import (
	"encoding/json"
	"testing"
)

func TestRuntimeChatInputLegacyRow(t *testing.T) {
	var input RuntimeChatInput
	if err := json.Unmarshal([]byte(`{"mode":"cluster","query":"inspect deployment"}`), &input); err != nil {
		t.Fatal(err)
	}
	if input.Mode != ModeCluster || input.Query != "inspect deployment" || len(input.History) != 0 || len(input.DisabledTools) != 0 {
		t.Fatalf("unexpected legacy run input: %+v", input)
	}
}
