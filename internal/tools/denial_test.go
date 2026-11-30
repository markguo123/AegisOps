package tools

import (
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/executor"
)

func TestKubectlDenialPresentation(t *testing.T) {
	cases := []struct {
		name, stderr, stdout, code, status string
	}{
		{"gateway policy", "Error from server (Forbidden): POLICY_DENIED: restricted change", "", ErrorPolicyDenied, ToolStatusDenied},
		{"admission", "Error from server (Forbidden): admission webhook denied the request", "", ErrorUpstreamDenied, ToolStatusDenied},
		{"stdout is data", "", "RBAC_DENIED: sample output", ErrorToolFailed, ToolStatusError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Present(ToolResult{Data: executor.Result{ExitCode: 1, Stderr: tc.stderr, Stdout: tc.stdout}})
			if got.Ok || got.ErrorCode != tc.code || got.Status != tc.status {
				t.Fatalf("got %+v, want %s/%s", got, tc.code, tc.status)
			}
		})
	}
}
