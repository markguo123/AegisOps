package session

import (
	"encoding/json"
	"testing"
)

func TestNewBoundSessionMode(t *testing.T) {
	m := NewManager(NewMemoryStore())
	bound, err := m.NewBoundSession("bound", "u", "c", "", "", []byte(`{"version":1,"clusterId":"c","targets":[{"clusterId":"c","actions":["read"]}]}`))
	if err != nil || bound.Mode != ModeCluster {
		t.Fatalf("bound mode: %v, %v", bound, err)
	}
	legacy, err := m.NewSessionForUser("legacy", "u", "", "", "")
	if err != nil || legacy.Mode != "" {
		t.Fatalf("unbound mode: %v, %v", legacy, err)
	}
	cli, err := m.NewSession("cli", "c", "", "")
	if err != nil || cli.Mode != "" {
		t.Fatalf("CLI mode: %v, %v", cli, err)
	}
}

func TestPlatformMode(t *testing.T) {
	coverage := json.RawMessage(`{"version":1,"clusterId":"c","targets":[{"clusterId":"c","actions":["read"]}]}`)
	for _, tt := range []struct {
		name string
		s    Session
		want Mode
	}{
		{"general", Session{UserID: "u", Mode: ModeGeneral}, ModeGeneral},
		{"legacy cluster", Session{UserID: "u", Cluster: "c", Coverage: coverage}, ModeCluster},
		{"explicit cluster", Session{UserID: "u", Mode: ModeCluster, Cluster: "c", Coverage: coverage}, ModeCluster},
		{"unbound legacy", Session{UserID: "u"}, ""},
		{"no owner", Session{Mode: ModeGeneral}, ""},
		{"general target", Session{UserID: "u", Mode: ModeGeneral, Cluster: "c"}, ""},
		{"general coverage", Session{UserID: "u", Mode: ModeGeneral, Coverage: coverage}, ""},
		{"damaged", Session{UserID: "u", Cluster: "c", Coverage: json.RawMessage(`{`)}, ""},
		{"wrong target", Session{UserID: "u", Cluster: "other", Coverage: coverage}, ""},
		{"conflicting nested target", Session{UserID: "u", Cluster: "c", Coverage: json.RawMessage(`{"version":1,"clusterId":"c","targets":[{"clusterId":"other"}]}`)}, ""},
		{"unsupported coverage", Session{UserID: "u", Cluster: "c", Coverage: json.RawMessage(`{"version":2,"clusterId":"c","targets":[{"clusterId":"c"}]}`)}, ""},
		{"empty coverage", Session{UserID: "u", Cluster: "c", Coverage: json.RawMessage(`{"version":1,"clusterId":"c","targets":[]}`)}, ""},
		{"unknown", Session{UserID: "u", Mode: "other"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.s.PlatformMode()
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
