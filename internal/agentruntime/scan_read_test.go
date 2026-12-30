package agentruntime

import (
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestRemoteDiagnosisCatalogAndScope(t *testing.T) {
	for _, off := range []string{"", "scan_cluster", "diagnose_resource", "diagnose_node", "diagnose_workload"} {
		reg := tools.NewRegistry()
		if err := registerRemoteDiagnosisTools(reg, &GeneralEngine{}, controlclient.RunClaim{}, "team", func(name string) bool { return name == off }); err != nil {
			t.Fatal(err)
		}
		for _, legacy := range []string{"scan_pod", "diagnose_pod", "diagnose_node", "diagnose_workload", "node_metrics"} {
			if _, ok := reg.Lookup(legacy); ok {
				t.Fatal("legacy or internal model entry", legacy)
			}
		}
		if tool, ok := reg.Lookup("scan_cluster"); ok {
			facts, err := tool.(tools.OperationDescriber).OperationFacts(json.RawMessage(`{}`))
			if err != nil || len(facts.Targets) != 1 || facts.Targets[0].Namespace != "team" {
				t.Fatalf("namespace scope lost %+v %v", facts, err)
			}
		} else if off != "scan_cluster" {
			t.Fatal("scan tool missing")
		}
	}
}
