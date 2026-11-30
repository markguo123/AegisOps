package agent

import (
	"encoding/json"
	"testing"
)

func TestToolTargetSummary(t *testing.T) {
	for _, tc := range []struct {
		tool, args, want string
	}{
		{"get_logs", `{"namespace":"apps","pod":"worker-0","token":"hidden"}`, "namespace=apps, pod=worker-0"},
		{"get_resource", `{"namespace":"apps","kind":" Secret ","name":"hidden"}`, ""},
		{"kubectl", `{"namespace":"apps","command":"hidden"}`, ""},
		{"get_logs", `{"namespace":"apps","pod":"bad\nname"}`, "namespace=apps"},
	} {
		if got := toolTargetSummary(tc.tool, json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.tool, got, tc.want)
		}
	}
}
