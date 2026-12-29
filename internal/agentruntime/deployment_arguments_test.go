package agentruntime

import (
	"encoding/json"
	"testing"
)

func TestParseDeploymentArguments(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		valid bool
	}{
		{"read", `{"namespace":"default","name":"web"}`, true},
		{"scale to zero", `{"namespace":"default","name":"web","replicas":0}`, true},
		{"unknown target field", `{"namespace":"default","name":"web","cluster":"other"}`, false},
		{"trailing object", `{"namespace":"default","name":"web"}{}`, false},
		{"negative replicas", `{"namespace":"default","name":"web","replicas":-1}`, false},
		{"missing namespace", `{"name":"web"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := parseDeploymentArguments(json.RawMessage(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatalf("parseDeploymentArguments() error = %v, want valid %t", err, tc.valid)
			}
			if tc.name == "scale to zero" && (args.Replicas == nil || *args.Replicas != 0) {
				t.Fatal("replicas must preserve explicit zero")
			}
		})
	}
}
