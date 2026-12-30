package controlapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// proposeControlledRead 处理 kubectl v3：只接受可证明只读的命令，把规范命令
// 与有限请求集一并冻结进执行规格。任何无法被有限请求集约束的构造都在此拒绝，
// 不进入审批或派发。
func (h *Handler) proposeControlledRead(w http.ResponseWriter, r *http.Request, identity Identity, runID string, input proposalInput) {
	scope := input.Spec.Arguments
	if input.Generation <= 0 || !token(input.ToolCallID) || strings.TrimSpace(scope.Command) == "" ||
		scope.Namespace != "" || scope.Name != "" || scope.Replicas != nil || scope.ObservationID != "" || scope.EventQuery != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "受控只读命令参数无效：只接受 command")
		return
	}
	analysis := cmdplan.Analyze(scope.Command)
	for _, call := range analysis.Calls {
		if call.Verb == "logs" {
			fail(w, r, 403, "POLICY_DENIED", "kubectl v3 不接受未绑定 Pod UID 的日志请求；请使用 get_logs 的 current/previous 受控入口。命令未执行，也未提交审批。")
			return
		}
	}
	if !analysis.ProvablyReadOnly || len(analysis.Program.Commands) == 0 {
		fail(w, r, 403, "POLICY_DENIED", "命令无法被证明只读，未执行也未提交审批。请改用明确的只读查询。")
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
	var policy session.RuntimeChatInput
	if json.Unmarshal([]byte(run.Input), &policy) != nil || slices.ContainsFunc(policy.DisabledTools, func(tool string) bool {
		return strings.TrimSpace(tool) == executionworker.KubectlToolName
	}) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	sess, err := h.runtime.Store.Sessions().Get(ctx, run.SessionID)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	if sess.Mode != session.ModeCluster || sess.Cluster == "" {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	set, canonical, err := requestset.Derive(analysis, sess.Namespace)
	if err != nil {
		fail(w, r, 403, "POLICY_DENIED", "该命令会触发无法约束的隐式请求，未执行也未提交审批。请改用受控的 get / logs / version 只读查询。")
		return
	}
	for _, rule := range set.Requests {
		if rule.Group == "" && rule.Resource == "configmaps" {
			fail(w, r, 403, "POLICY_DENIED", "ConfigMap 必须通过 get_resource/list_resources 的安全字段投影读取，禁止原始命令绕过数据出口约束。命令未执行，也未提交审批。")
			return
		}
	}
	access, err := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	if err != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	limited := coverage.Limit(access)
	for _, rule := range set.Requests {
		if rule.Purpose != requestset.PurposePrimary {
			continue
		}
		namespace := rule.Namespace
		switch rule.Scope {
		case requestset.ScopeCluster:
			namespace = ""
		case requestset.ScopeAllNamespaces:
			namespace = "*"
		}
		if sess.Namespace != "" && (rule.Scope != requestset.ScopeNamespace || rule.Namespace != sess.Namespace) {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		action := authz.ActionRead
		if rule.Subresource == "log" {
			action = authz.ActionLogs
		}
		target := authz.Target{ClusterID: sess.Cluster, Namespace: namespace, ClusterScoped: rule.Scope == requestset.ScopeCluster,
			Resource: rule.Group + "/" + rule.Resource, Subresource: rule.Subresource, Name: rule.Name, Actions: []string{action}}
		if access.Check(target) != nil || limited.Check(target) != nil {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	target := struct {
		ClusterID         string            `json:"clusterId"`
		RequestSetVersion int               `json:"requestSetVersion"`
		Requests          []requestset.Rule `json:"requests"`
	}{ClusterID: sess.Cluster, RequestSetVersion: set.RequestSetVersion, Requests: set.Requests}
	frozenTarget, err := json.Marshal(target)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	frozenArgs, err := json.Marshal(struct {
		Command string `json:"command"`
	}{Command: canonical})
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	callDigest := store.ExecutionFieldDigest(runID + "\x00" + input.ToolCallID)
	spec := store.ExecutionSpec{
		ExecutionID: "read-" + callDigest, RunID: runID, SessionID: sess.ID, ToolCallID: input.ToolCallID,
		ActorID: sess.UserID, ToolName: executionworker.KubectlToolName, ToolVersion: executionworker.KubectlReadVersion,
		OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version,
		ApprovalID: "read-" + callDigest, ApprovalKind: "auto_read",
		Arguments: string(frozenArgs), Target: string(frozenTarget), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]",
		GoalID: run.GoalID, GoalVersion: run.GoalVersion, StepID: run.StepID,
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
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
	h.Notify(spec.ExecutorType)
	reply(w, r, http.StatusOK, receipt.Proposal, nil)
}
