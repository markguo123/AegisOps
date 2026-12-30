package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

func PodExecObservationID(executionID string, generation int64, requestID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", executionID, generation, requestID)))
	return hex.EncodeToString(sum[:])
}

// PodExecObserveTarget is an internal read-only preparation scope, never an
// exec permit. It intentionally contains a digest instead of command text.
type PodExecObserveTarget struct {
	ClusterID  string `json:"clusterId"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	Container  string `json:"container"`
	ArgvDigest string `json:"argvDigest"`
	Verb       string `json:"verb"`
	ToolCallID string `json:"toolCallId"`
}

// PodExecObservation is delivered directly by an authenticated Gateway to API.
// Worker results can reference it but cannot create it.
type PodExecObservation struct {
	SecretDelivery *json.RawMessage `json:"secretDelivery,omitempty"`
	// resource_read_observation uses the same trusted Gateway journal. These
	// fields never authorize exec; exec-only proof fields must remain empty.
	NextPageTokenDigest string    `json:"nextPageTokenDigest,omitempty"`
	ContainerNames      []string  `json:"containerNames,omitempty"`
	InitContainerNames  []string  `json:"initContainerNames,omitempty"`
	Kind                string    `json:"kind"`
	RequestID           string    `json:"requestId"`
	ObservationID       string    `json:"observationId"`
	ExecutionID         string    `json:"executionId"`
	Generation          int64     `json:"claimGeneration"`
	LeaseID             string    `json:"leaseId"`
	SpecDigest          string    `json:"specDigest"`
	CredentialVersion   string    `json:"credentialVersion"`
	PodUID              string    `json:"podUid"`
	Container           string    `json:"container"`
	ContainerID         string    `json:"containerId"`
	IsolationSnapshot   string    `json:"isolationSnapshot"`
	Verb                string    `json:"verb"`
	RBACAllowed         bool      `json:"rbacAllowed"`
	ObservedAt          time.Time `json:"observedAt"`
	ExpiresAt           time.Time `json:"expiresAt"`
	Failure             string    `json:"failure,omitempty"`
}
