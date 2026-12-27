package cli

import (
	"strings"
	"testing"
)

func TestToolExecutorRejectsInvalidAssembly(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing identity", nil, "distinct workload IDs"},
		{"insecure API", []string{"--instance", "executor-1", "--trust-domain", "example.internal",
			"--api-workload-id", "api-id", "--gateway-workload-id", "gateway-id", "--state-dir", t.TempDir(),
			"--api", "http://api.example.internal", "--gateway", "https://gateway.example.internal"}, "HTTPS origins"},
		{"shared identity", []string{"--instance", "executor-1", "--trust-domain", "example.internal",
			"--api-workload-id", "same", "--gateway-workload-id", "same", "--state-dir", t.TempDir()}, "distinct workload IDs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newToolExecutorCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid assembly produced error %v", err)
			}
		})
	}
}
