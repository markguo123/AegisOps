package model

import "time"

type SecretRevealTicket struct {
	ID                string    `json:"id"`
	SessionID         string    `json:"sessionId"`
	ActorID           string    `json:"actorId"`
	SessionHash       string    `json:"sessionHash"`
	ClusterID         string    `json:"clusterId"`
	Namespace         string    `json:"namespace"`
	Name              string    `json:"name"`
	Keys              []string  `json:"keys"`
	CredentialVersion string    `json:"credentialVersion"`
	ExpiresAt         time.Time `json:"expiresAt"`
}
