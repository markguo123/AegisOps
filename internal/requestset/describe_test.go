package requestset

import (
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"testing"
)

func TestDescribeFreezesSingleExactPrimary(t *testing.T) {
	set, _ := derive(t, "kubectl describe deployment api", "prod")
	rule := findPrimary(t, set, "deployments", "api")
	if rule.Namespace != "prod" || rule.Verb != "get" {
		t.Fatal(rule)
	}
	for _, r := range set.Requests {
		if r.Purpose == PurposeRelated {
			t.Fatal("implicit dependency granted")
		}
	}
	for _, command := range []string{"kubectl describe pod -n prod", "kubectl describe pod api -n prod | head -n 1", "kubectl describe pod api -n prod; kubectl get pods -n prod", "kubectl describe secret key -n prod"} {
		a := cmdplan.Analyze(command)
		if a.ProvablyReadOnly {
			if _, _, err := Derive(a, ""); err == nil {
				t.Fatal("unbounded describe accepted", command)
			}
		}
	}
}
