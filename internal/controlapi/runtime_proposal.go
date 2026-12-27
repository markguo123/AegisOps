package controlapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/apimachinery/pkg/util/validation"
)

func (h *Handler) proposeRunExecution(w http.ResponseWriter, r *http.Request, identity Identity, runID string) {
	if h.control == nil || h.control.Versions == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行提议服务尚未就绪")
		return
	}
	if !token(r.Header.Get("Idempotency-Key")) || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
		fail(w, r, 400, "INVALID_ARGUMENT", "执行提议请求无效")
		return
	}
	var input struct {
		Generation int64  `json:"claimGeneration"`
		ToolCallID string `json:"toolCallId"`
		Spec       struct {
			ToolName    string `json:"toolName"`
			ToolVersion string `json:"toolVersion"`
			Arguments   struct {
				Namespace     string `json:"namespace"`
				Name          string `json:"name"`
				Replicas      *int32 `json:"replicas,omitempty"`
				ObservationID string `json:"observationId,omitempty"`
			} `json:"arguments"`
		} `json:"executionSpec"`
	}
	if !decode(w, r, &input) {
		return
	}
	scope := input.Spec.Arguments
	scale := input.Spec.ToolName == "scale_deployment"
	valid := input.Spec.ToolName == "get_deployment" && scope.Replicas == nil && scope.ObservationID == ""
	if scale {
		valid = scope.Replicas != nil && *scope.Replicas >= 0 && token(scope.ObservationID)
	}
	if input.Generation <= 0 || !token(input.ToolCallID) ||
		!valid || input.Spec.ToolVersion != "1" ||
		len(validation.IsDNS1123Label(scope.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(scope.Name)) != 0 {
		fail(w, r, 400, "INVALID_ARGUMENT", "工具、版本或目标名称无效")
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
	var policy struct {
		DisabledTools []string `json:"disabledTools"`
	}
	if json.Unmarshal([]byte(run.Input), &policy) != nil || slices.ContainsFunc(policy.DisabledTools, func(tool string) bool {
		tool = strings.TrimSpace(tool)
		return tool == input.Spec.ToolName || (scale && tool == "get_deployment")
	}) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	sess, err := h.runtime.Store.Sessions().Get(ctx, run.SessionID)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	if sess.Mode != session.ModeCluster || sess.Cluster == "" || (sess.Namespace != "" && sess.Namespace != scope.Namespace) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	target := authz.Target{ClusterID: sess.Cluster, Namespace: scope.Namespace, Resource: "apps/deployments", Name: scope.Name, Actions: []string{authz.ActionRead}}
	if scale {
		target.Actions = append(target.Actions, authz.ActionOperate)
	}
	access, err := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	if err != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) ||
		access.Check(target) != nil || coverage.Limit(access).Check(target) != nil {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	fields := map[string]string{
		"clusterId": sess.Cluster, "namespace": scope.Namespace, "name": scope.Name,
		"kind": "Deployment", "group": "apps", "resource": "deployments",
	}
	if scale {
		if err := h.bindScaleObservation(ctx, fence, scope.ObservationID, version, fields); err != nil {
			runtimeFailure(w, r, err)
			return
		}
	}
	frozenTarget, _ := json.Marshal(fields)
	callDigest := store.ExecutionFieldDigest(runID + "\x00" + input.ToolCallID)
	spec := store.ExecutionSpec{
		ExecutionID: "get-" + callDigest, RunID: runID, SessionID: sess.ID, ToolCallID: input.ToolCallID,
		ActorID: sess.UserID, ToolName: input.Spec.ToolName, ToolVersion: input.Spec.ToolVersion,
		OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version,
		ApprovalID: "read-" + callDigest, ApprovalKind: "auto_read",
		Arguments: "{}", Target: string(frozenTarget), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
		GoalID: run.GoalID, GoalVersion: run.GoalVersion, StepID: run.StepID,
	}
	if scale {
		spec.ExecutionID = "scale-" + callDigest
		spec.ApprovalID, spec.ApprovalKind = "approval-"+callDigest, "human"
		spec.Arguments = fmt.Sprintf(`{"replicas":%d}`, *scope.Replicas)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
	if scale {
		summary := fmt.Sprintf("将集群 %s 的 Deployment %s/%s 扩缩至 %d 个副本，可能影响服务可用性。", sess.Cluster, scope.Namespace, scope.Name, *scope.Replicas)
		receipt, err := h.runtime.Store.ProposeRunHumanWrite(ctx, requestKey(r, identity, input), fence, spec, summary, "[]")
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		reply(w, r, http.StatusOK, receipt.Proposal, nil)
		return
	}
	decision := store.AutoReadDecision{
		DecisionID: spec.ApprovalID, ExecutionID: spec.ExecutionID, ActorID: spec.ActorID,
		ToolName: spec.ToolName, ToolVersion: spec.ToolVersion, Policy: store.AutoReadPolicy,
		ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target),
		ExpiresAt: time.Now().UTC().Add(2 * time.Minute),
	}
	receipt, err := h.runtime.Store.ProposeRunAutoRead(ctx, requestKey(r, identity, input), fence, spec, decision)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	reply(w, r, http.StatusOK, receipt.Proposal, nil)
}

// Bind writes only to an observation made by the Worker in this run.
func (h *Handler) bindScaleObservation(ctx context.Context, fence store.RunFence, id, version string, fields map[string]string) error {
	view, err := h.runtime.Store.ReadRunExecution(ctx, fence, id)
	if err != nil {
		return err
	}
	source, err := h.control.Store.GetCanonicalExecution(ctx, id)
	if err != nil {
		return err
	}
	var observed struct {
		Confirmed    bool
		ObjectStatus struct {
			Found                bool
			UID, ResourceVersion string
		}
	}
	var target map[string]string
	if source.ToolName != "get_deployment" || source.ToolVersion != "1" || source.CredentialVersion != version ||
		source.SpecDigest != view.SpecDigest || view.Status != "succeeded" || view.Result == nil ||
		json.Unmarshal(view.Result.Summary, &observed) != nil || !observed.Confirmed || !observed.ObjectStatus.Found ||
		observed.ObjectStatus.UID == "" || observed.ObjectStatus.ResourceVersion == "" || json.Unmarshal([]byte(source.Target), &target) != nil {
		return store.ErrRunClaimConflict
	}
	for key, value := range fields {
		if target[key] != value {
			return store.ErrRunClaimConflict
		}
	}
	fields["uid"], fields["resourceVersion"] = observed.ObjectStatus.UID, observed.ObjectStatus.ResourceVersion
	return nil
}
