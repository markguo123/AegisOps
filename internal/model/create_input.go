package model

import "time"

type CreateSecretInput struct {
	ExecutionID string    `json:"executionId"`
	SessionID   string    `json:"sessionId"`
	ActorID     string    `json:"actorId"`
	Namespace   string    `json:"namespace"`
	Name        string    `json:"name"`
	Key         string    `json:"key"`
	Ciphertext  string    `json:"ciphertext,omitempty"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

func (i CreateSecretInput) Identity() string { return i.Namespace + "/" + i.Name + "/" + i.Key }
