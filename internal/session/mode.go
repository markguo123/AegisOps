package session

import (
	"encoding/json"
	"fmt"
)

type Mode string

const (
	ModeGeneral Mode = "general"
	ModeCluster Mode = "cluster"
)

// PlatformMode validates persisted platform boundaries. An empty legacy mode
// never turns an unbound or damaged record into a general conversation.
// Independent CLI stores do not use this platform classification.
func (s *Session) PlatformMode() (Mode, error) {
	if s.UserID == "" {
		return "", fmt.Errorf("platform session owner missing")
	}
	switch s.Mode {
	case ModeGeneral:
		if s.Cluster != "" || s.Namespace != "" || len(s.Coverage) != 0 {
			return "", fmt.Errorf("general session contains cluster binding")
		}
		return ModeGeneral, nil
	case "", ModeCluster:
		// Decode only the persisted boundary envelope here. Live permission
		// checks remain in authz; session must not depend on the store layer.
		var c struct {
			Version   int    `json:"version"`
			ClusterID string `json:"clusterId"`
			Targets   []struct {
				ClusterID string `json:"clusterId"`
			} `json:"targets"`
		}
		if s.Cluster == "" || json.Unmarshal(s.Coverage, &c) != nil || c.Version != 1 || c.ClusterID != s.Cluster || len(c.Targets) == 0 {
			return "", fmt.Errorf("invalid cluster session coverage")
		}
		for _, target := range c.Targets {
			if target.ClusterID != s.Cluster {
				return "", fmt.Errorf("conflicting cluster session target")
			}
		}
		return ModeCluster, nil
	default:
		return "", fmt.Errorf("unknown platform session mode")
	}
}
