package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func (h *Handler) proposeScanRead(w http.ResponseWriter, r *http.Request, identity Identity, runID string, input proposalInput) {
	a := input.Spec.Arguments
	if input.Generation <= 0 || !token(input.ToolCallID) || input.Spec.ToolVersion != "1" || a.ScanQuery == nil || a.ReadQuery != nil || a.Command != "" || a.Namespace != "" || a.Name != "" || a.Replicas != nil || a.ObservationID != "" || a.EventQuery != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "扫描参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	fence := store.RunFence{RunID: runID, WorkerID: holderID(identity), Generation: input.Generation}
	run, err := h.runtime.Authorize(ctx, fence)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	if run.TaskID != "" || run.SessionID == "" || run.TurnID == "" {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	sess, err := h.runtime.Store.Sessions().Get(ctx, run.SessionID)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	q, err := a.ScanQuery.Normalize(input.Spec.ToolName, sess.Namespace)
	if err != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "扫描范围或对象无效")
		return
	}
	var policy session.RuntimeChatInput
	disabled := func(name string) bool {
		return slices.ContainsFunc(policy.DisabledTools, func(s string) bool { return strings.TrimSpace(s) == name })
	}
	if json.Unmarshal([]byte(run.Input), &policy) != nil || sess.Mode != session.ModeCluster || sess.Cluster == "" || disabled(input.Spec.ToolName) || input.Spec.ToolName == "node_metrics" && (disabled("get_node_usage") || disabled("get_resource") && disabled("list_resources")) || q.Kind == "Pod" && disabled("diagnose_pod") && disabled("scan_pod") || q.Kind == "Node" && disabled("diagnose_node") || slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet"}, q.Kind) && disabled("diagnose_workload") {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	access, err := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	primary := q.Primary(input.Spec.ToolName, sess.Cluster)
	if err != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) || sess.Namespace != "" && (primary.ClusterScoped || q.Namespace != sess.Namespace) || access.Check(primary) != nil || coverage.Limit(access).Check(primary) != nil {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	target := scanread.Target{ClusterID: sess.Cluster, Tool: input.Spec.ToolName, Query: q}
	for _, resource := range scanread.Resources {
		t := authz.Target{ClusterID: sess.Cluster, Namespace: q.Namespace, ClusterScoped: resource.Cluster, Resource: resource.Key(), Actions: []string{authz.ActionRead}}
		if !resource.Cluster && t.Namespace == "" {
			t.Namespace = "*"
		}
		if sess.Namespace != "" && resource.Cluster {
			continue
		}
		if input.Spec.ToolName == "node_metrics" && resource.Key() != "/nodes" && resource.Key() != "metrics.k8s.io/nodes" {
			continue
		}
		if access.Check(t) == nil && coverage.Limit(access).Check(t) == nil {
			target.Allowed = append(target.Allowed, resource.Key())
		}
	}
	if primary.Name != "" && !slices.Contains(target.Allowed, primary.Resource) {
		target.Allowed = append(target.Allowed, primary.Resource)
		target.ExactPrimary = true
	}
	if len(target.Allowed) == 0 {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	logTarget := primary
	logTarget.Resource = "/pods"
	logTarget.Subresource = "log"
	logTarget.Name = ""
	logTarget.Actions = []string{authz.ActionLogs}
	if input.Spec.ToolName != "node_metrics" && !disabled("get_logs") && access.Check(logTarget) == nil && coverage.Limit(access).Check(logTarget) == nil {
		target.Allowed = append(target.Allowed, "/pods/log")
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	digest := store.ExecutionFieldDigest(runID + "\x00" + input.ToolCallID)
	target.ScanRunID = "scan-" + digest
	if err := h.bindScanHistory(ctx, &target, sess.UserID, sess.ID, version); err != nil {
		runtimeFailure(w, r, err)
		return
	}
	frozen, _ := json.Marshal(target)
	spec := store.ExecutionSpec{ExecutionID: "scan-" + digest, RunID: runID, SessionID: sess.ID, ToolCallID: input.ToolCallID, ActorID: sess.UserID, ToolName: input.Spec.ToolName, ToolVersion: "1", OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version, ApprovalID: "scan-" + digest, ApprovalKind: "auto_read", Arguments: "{}", Target: string(frozen), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", GoalID: run.GoalID, GoalVersion: run.GoalVersion, StepID: run.StepID}
	raw, _ := json.Marshal(spec)
	spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
	decision := store.AutoReadDecision{DecisionID: spec.ApprovalID, ExecutionID: spec.ExecutionID, ActorID: spec.ActorID, ToolName: spec.ToolName, ToolVersion: spec.ToolVersion, Policy: store.AutoReadPolicy, ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target), ExpiresAt: time.Now().UTC().Add(5 * time.Minute)}
	receipt, err := h.runtime.Store.ProposeRunAutoRead(ctx, requestKey(r, identity, input), fence, spec, decision)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	h.Notify(spec.ExecutorType)
	reply(w, r, http.StatusOK, receipt.Proposal, nil)
}
