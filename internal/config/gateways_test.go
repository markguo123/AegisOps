package config

import (
	"strings"
	"testing"
)

// gatewayPeerConfig returns a configuration whose internal service plane is
// enabled and lists the given Gateway replicas. Only the revocation broadcast
// targets are varied by the cases below.
func gatewayPeerConfig(t *testing.T, peers ...PlatformGatewayPeerConfig) *Config {
	t.Helper()
	cfg, err := Load(LoadOptions{NoEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Platform.Internal = PlatformInternalConfig{
		Enabled:     true,
		Addr:        ":9443",
		StateDir:    t.TempDir(),
		TrustDomain: "aegisops.internal",
		Instance:    "api1",
		Names:       []string{"api.aegisops.internal"},
		Gateways:    peers,
	}
	return cfg
}

func TestInternalGatewayPeers(t *testing.T) {
	valid := []PlatformGatewayPeerConfig{
		{Instance: "gateway-0", Endpoint: "https://gateway-0.gateway.aegisops.internal:9444"},
		{Instance: "gateway-1", Endpoint: "https://gateway-1.gateway.aegisops.internal:9444"},
	}
	if err := gatewayPeerConfig(t, valid...).Validate(); err != nil {
		t.Fatalf("valid Gateway replica list rejected: %v", err)
	}
	cases := []struct {
		name  string
		peers []PlatformGatewayPeerConfig
		want  string
	}{
		{"duplicate replica", []PlatformGatewayPeerConfig{valid[0], valid[0]}, "twice"},
		{"plain http", []PlatformGatewayPeerConfig{{Instance: "gateway-0", Endpoint: "http://gateway-0:9444"}}, "https origin"},
		{"path", []PlatformGatewayPeerConfig{{Instance: "gateway-0", Endpoint: "https://gateway-0:9444/revoke"}}, "https origin"},
		{"missing instance", []PlatformGatewayPeerConfig{{Instance: "", Endpoint: "https://gateway-0:9444"}}, "instance"},
		{"bad instance", []PlatformGatewayPeerConfig{{Instance: "gateway/0", Endpoint: "https://gateway-0:9444"}}, "instance"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := gatewayPeerConfig(t, tc.peers...).Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
	// Without the internal listener there is nothing to broadcast to, so a
	// leftover peer list must not block a configuration that never uses it.
	disabled := gatewayPeerConfig(t, PlatformGatewayPeerConfig{Instance: "gateway-0", Endpoint: "http://gateway-0"})
	disabled.Platform.Internal.Enabled = false
	if err := disabled.Validate(); err != nil {
		t.Fatalf("disabled internal plane rejected: %v", err)
	}
}
