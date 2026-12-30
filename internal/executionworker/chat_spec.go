package executionworker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

func freezeChatSpec(spec store.ExecutionSpec, target, args any, validate func(store.ExecutionSpec) error) (*store.ExecutionSpec, error) {
	if spec.ExecutionID == "" || spec.SessionID == "" || spec.ActorID == "" || spec.ToolCallID == "" ||
		spec.ApprovalID == "" || spec.CredentialVersion == "" {
		return nil, errors.New("incomplete prepared chat execution")
	}
	if spec.ToolVersion == "" {
		spec.ToolVersion = "1"
	}
	spec.ExecutorType = "cluster_tool"
	spec.OriginType, spec.OriginID = "session", spec.SessionID
	spec.ApprovalKind = "human"
	spec.IdentityRef, spec.OutputPolicy, spec.ContentRefs = "{}", "{}", "[]"
	targetJSON, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	spec.Target, spec.Arguments = string(targetJSON), string(argsJSON)
	if err := validate(spec); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(payload)
	spec.SpecDigest = hex.EncodeToString(digest[:])
	return &spec, nil
}
