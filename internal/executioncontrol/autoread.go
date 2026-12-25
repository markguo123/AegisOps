package executioncontrol

import (
	"context"
	"encoding/json"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

// ReadOnlyPolicy is the server-side proof that a frozen tool call is read-only.
// Only calls accepted by this policy may obtain an auto read-only decision.
type ReadOnlyPolicy func(toolName, toolVersion string, arguments json.RawMessage) bool

// ProposeAutoRead records a verifiable read-only policy decision and its
// approved execution. It never fabricates a TaskApproval row and refuses any
// call the policy cannot prove read-only.
func (s *Service) ProposeAutoRead(ctx context.Context, policy ReadOnlyPolicy, spec store.ExecutionSpec, decisionID string, ttl time.Duration) error {
	if s == nil || s.Store == nil || policy == nil || decisionID == "" || spec.ApprovalKind != "auto_read" || spec.ApprovalID != decisionID {
		return ErrAccessDenied
	}
	if spec.ExecutorType != "cluster_tool" || spec.ExecutionID == "" || spec.ActorID == "" || spec.ToolName == "" || spec.ToolVersion == "" {
		return ErrAccessDenied
	}
	if !json.Valid([]byte(spec.Arguments)) || !json.Valid([]byte(spec.Target)) {
		return ErrAccessDenied
	}
	if !policy(spec.ToolName, spec.ToolVersion, json.RawMessage(spec.Arguments)) {
		return ErrAccessDenied
	}
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	if ttl > 10*time.Minute {
		ttl = 10 * time.Minute
	}
	decision := store.AutoReadDecision{
		DecisionID: decisionID, ExecutionID: spec.ExecutionID, ActorID: spec.ActorID,
		ToolName: spec.ToolName, ToolVersion: spec.ToolVersion,
		ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target),
		Policy: store.AutoReadPolicy, ExpiresAt: time.Now().UTC().Add(ttl),
	}
	return s.Store.CreateAutoReadExecution(ctx, spec, decision)
}
