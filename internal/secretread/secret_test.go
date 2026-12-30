package secretread

import (
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	"strings"
	"testing"
)

func TestSealedDeliveryBindingAndSafeProjection(t *testing.T) {
	private, public, e := NewReceiver()
	if e != nil {
		t.Fatal(e)
	}
	defer clear(private[:])
	secret := "one-turn-sensitive-value"
	result := tools.ToolResult{Data: map[string]string{"key": "token"}, ModelOnly: map[string]string{"value": secret}, SensitiveValues: []string{secret}}
	sealed, e := Seal(public, "spec", result)
	if e != nil {
		t.Fatal(e)
	}
	wire, _ := json.Marshal(Delivery{Ciphertext: sealed, Recipient: public, Result: &result})
	if strings.Contains(string(wire), secret) {
		t.Fatal("plaintext in delivery")
	}
	opened, e := Open(private, public, "spec", sealed, result)
	if e != nil || opened.ModelOnly == nil || len(opened.SensitiveValues) != 1 {
		t.Fatal("missing sealed value", e)
	}
	if _, e = Open(private, public, "different", sealed, result); e == nil {
		t.Fatal("cross-spec delivery")
	}
	other, _, _ := NewReceiver()
	defer clear(other[:])
	if _, e = Open(other, public, "spec", sealed, result); e == nil {
		t.Fatal("wrong process accepted delivery")
	}
}
func TestSecretTargetRejectsAlternateReads(t *testing.T) {
	target := Target{ClusterID: "cluster", Query: Query{Namespace: "prod", Name: "private", Keys: []string{"token"}, Reason: "diagnose", Operation: "read", ExposeToModel: true}}
	if _, e := target.Check(target.URI()); e != nil {
		t.Fatal(e)
	}
	for _, uri := range []string{"/api/v1/namespaces/other/secrets/private", "/api/v1/namespaces/prod/secrets", "/api/v1/namespaces/prod/secrets/private?watch=true", "/api/v1/namespaces/prod/configmaps/config"} {
		if _, e := target.Check(uri); e == nil {
			t.Fatal("unbound read", uri)
		}
	}
}
