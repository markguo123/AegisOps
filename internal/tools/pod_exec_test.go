package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/authz"
)

func TestKubectlGlobalNamespaceExecRequiresApproval(t *testing.T) {
	tool := &kubectlTool{runner: &fakeWriteRunner{}}
	for _, command := range []string{"kubectl -n team exec api -- id", "kubectl --namespace=team exec api -- ls /app"} {
		raw, _ := json.Marshal(map[string]string{"command": command})
		if !tool.RequiresHumanApproval(raw) || tool.IsReadOnly(raw) {
			t.Fatalf("missing mandatory approval: %s", command)
		}
	}
}
func TestClusterMetadataScopeAndAuthCanI(t *testing.T) {
	scope := AccessScope{Policy: &authz.EffectiveAccess{ClusterID: "c", Rules: []authz.AccessRule{{ScopeType: authz.ScopeNamespace, Namespaces: []string{"team"}, ResourceProfile: "builtin_namespaced", Actions: []string{authz.ActionRead}}}}}
	for _, cmd := range []string{"kubectl version", "kubectl api-resources", "kubectl auth can-i get pods -n team"} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		if err := scope.Check("kubectl", raw); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
}

func TestDiscoveryNeverGrantsUnsupportedResources(t *testing.T) {
	scope := AccessScope{RequestContext: context.Background(), Policy: &authz.EffectiveAccess{ClusterID: "c", Rules: []authz.AccessRule{{ScopeType: authz.ScopeNamespace, Namespaces: []string{"team"}, ResourceProfile: "builtin_namespaced", Actions: []string{authz.ActionRead}}}}}
	for _, res := range []string{"pods", "widgets", "secrets"} {
		scope.ResolveResource = func(context.Context, string) (string, string, bool, error) { return "", res, false, nil }
		raw := json.RawMessage(`{"command":"kubectl get customalias -n team"}`)
		err := scope.Check("kubectl", raw)
		if (err == nil) != (res == "pods") {
			t.Fatalf("resource=%s: %v", res, err)
		}
	}
}
