package gatewayresolver

import "testing"

func TestPinnedPrincipal(t *testing.T) {
	cases := []struct {
		name  string
		raw   string
		valid bool
	}{
		{"exact api instance", "spiffe://aegisops.internal/api/api/api-0", true},
		{"audience and role only", "spiffe://aegisops.internal/api/api", true},
		{"trailing slash", "spiffe://aegisops.internal/api/api/", false},
		{"wrong audience", "spiffe://aegisops.internal/gateway/tool-executor/worker-0", false},
		{"wrong role", "spiffe://aegisops.internal/api/gateway/api-0", false},
		{"invalid instance", "spiffe://aegisops.internal/api/api/bad_instance!", false},
		{"extra path", "spiffe://aegisops.internal/api/api/api-0/extra", false},
		{"not spiffe", "https://api.internal/api/api", false},
		{"query", "spiffe://aegisops.internal/api/api?x=1", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pin, ok := pinnedPrincipal(c.raw)
			if ok != c.valid {
				t.Fatalf("pinnedPrincipal(%q) valid=%v, want %v", c.raw, ok, c.valid)
			}
			if ok && pin == nil {
				t.Fatalf("pinnedPrincipal(%q) returned nil pin", c.raw)
			}
		})
	}
}

func TestPrincipalMatches(t *testing.T) {
	tests := []struct {
		name  string
		pin   string
		peer  string
		match bool
	}{
		{"exact pin same replica", "spiffe://aegisops.internal/api/api/api-a", "spiffe://aegisops.internal/api/api/api-a", true},
		{"exact pin other replica", "spiffe://aegisops.internal/api/api/api-a", "spiffe://aegisops.internal/api/api/api-b", false},
		{"wildcard pin any replica", "spiffe://aegisops.internal/api/api", "spiffe://aegisops.internal/api/api/api-b", true},
		{"wildcard pin wrong domain", "spiffe://aegisops.internal/api/api", "spiffe://other.internal/api/api/api-a", false},
		{"wildcard pin wrong audience", "spiffe://aegisops.internal/api/api", "spiffe://aegisops.internal/gateway/api/api-a", false},
		{"wildcard pin wrong role", "spiffe://aegisops.internal/api/api", "spiffe://aegisops.internal/api/runner/api-a", false},
		{"wildcard pin extra path", "spiffe://aegisops.internal/api/api", "spiffe://aegisops.internal/api/api/api-a/extra", false},
		{"wildcard pin not spiffe", "spiffe://aegisops.internal/api/api", "https://aegisops.internal/api/api/api-a", false},
		{"wildcard pin no path", "spiffe://aegisops.internal/api/api", "spiffe://aegisops.internal", false},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			pin, ok := pinnedPrincipal(c.pin)
			if !ok {
				t.Fatalf("pin %q rejected", c.pin)
			}
			if got := principalMatches(pin, c.peer); got != c.match {
				t.Fatalf("principalMatches(%q, %q)=%v, want %v", c.pin, c.peer, got, c.match)
			}
		})
	}
}
