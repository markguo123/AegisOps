package model

import "time"

type SecretConsumer struct {
	ExecutionID string    `json:"executionId"`
	RunID       string    `json:"runId"`
	Holder      string    `json:"holder"`
	Generation  int64     `json:"claimGeneration"`
	PublicKey   string    `json:"publicKey"`
	ExpiresAt   time.Time `json:"expiresAt"`
}
