package controlapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func (h *Handler) proposeOperation(w http.ResponseWriter, r *http.Request, identity Identity, runID string, input proposalInput) {
	a := input.Spec.Arguments
	if input.Generation <= 0 || !token(input.ToolCallID) || a.Operation == nil || a.ReadQuery != nil || a.ScanQuery != nil || a.Namespace != "" || a.Name != "" || a.Command != "" || a.Replicas != nil || a.EventQuery != nil || a.ObservationID != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "变更请求无效")
		return
	}
	prepare := input.Spec.ToolName == operationplan.PrepareTool
	if prepare && input.Spec.ToolVersion != "1" || prepare != (a.Operation.Source == "") {
		fail(w, r, 400, "INVALID_ARGUMENT", "变更阶段或版本无效")
		return
	}
	program, err := cmdplan.ControlledProgram(a.Operation.Command)
	if err != nil || cmdplan.Analyze(a.Operation.Command).ProvablyReadOnly || approval.IsForbiddenCommand(a.Operation.Command) || approval.IsDenied(h.control.PodExecDenyOps, a.Operation.Command) {
		fail(w, r, 403, "POLICY_DENIED", "命令未满足受控变更契约")
		return
	}
	command := cmdplan.RenderProgram(program)
	if store.RedactJSONPayload(command) != command {
		fail(w, r, 403, "POLICY_DENIED", "敏感值不能进入持久变更参数")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	fence := store.RunFence{RunID: runID, WorkerID: holderID(identity), Generation: input.Generation}
	run, err := h.runtime.Authorize(ctx, fence)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	sess, err := h.runtime.Store.Sessions().Get(ctx, run.SessionID)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	var policy session.RuntimeChatInput
	if run.TaskID != "" || sess.Mode != session.ModeCluster || json.Unmarshal([]byte(run.Input), &policy) != nil || slices.ContainsFunc(policy.DisabledTools, func(name string) bool { return strings.TrimSpace(name) == "kubectl" }) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	access, err := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	if err != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	target := operationplan.Target{ClusterID: sess.Cluster, Namespace: sess.Namespace, Command: command, Prepare: prepare, Source: a.Operation.Source}
	seen := map[string]bool{}
	for _, boundary := range coverage.Targets {
		for _, resource := range scanread.Resources {
			if resource.Name == "secrets" || boundary.ClusterScoped != resource.Cluster {
				continue
			}
			for _, action := range []string{authz.ActionRead, authz.ActionOperate, authz.ActionDestroy} {
				t := authz.Target{ClusterID: sess.Cluster, Namespace: boundary.Namespace, ClusterScoped: resource.Cluster, Resource: resource.Key(), Actions: []string{action}}
				if target.Namespace != "" && (resource.Cluster || t.Namespace != "*" && t.Namespace != target.Namespace) {
					continue
				}
				if target.Namespace != "" {
					t.Namespace = target.Namespace
				}
				raw, _ := json.Marshal(t)
				if !seen[string(raw)] && access.Check(t) == nil && coverage.Limit(access).Check(t) == nil {
					target.Allowed = append(target.Allowed, t)
					seen[string(raw)] = true
				}
			}
		}
	}
	if len(target.Allowed) == 0 {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	// Data destruction is rejected before any preparatory tool request.
	for _, branch := range program.Commands {
		for _, stage := range branch.Stages {
			if stage.Kind != cmdplan.StageKubectl {
				continue
			}
			single := cmdplan.RenderProgram(cmdplan.Program{Commands: []cmdplan.Command{{Stages: []cmdplan.Stage{stage}}}})
			intent := approval.ParseCommandTarget(single)
			if intent.Operation != "delete" {
				continue
			}
			if intent.Kind == "" {
				fail(w, r, 403, "POLICY_DENIED", "无法冻结删除目标")
				return
			}
			get := "kubectl get " + cmdplan.QuoteWord(intent.Kind)
			if intent.Name != "" {
				get += " " + cmdplan.QuoteWord(intent.Name)
			}
			if intent.Namespace != "" {
				get += " -n " + cmdplan.QuoteWord(intent.Namespace)
			}
			set, _, err := requestset.Derive(cmdplan.Analyze(get), sess.Namespace)
			if err != nil {
				fail(w, r, 403, "POLICY_DENIED", "无法冻结删除资源范围")
				return
			}
			for _, rule := range set.Requests {
				if rule.Purpose != requestset.PurposePrimary {
					continue
				}
				ns := rule.Namespace
				if rule.Scope == requestset.ScopeAllNamespaces {
					ns = "*"
				}
				t := authz.Target{ClusterID: sess.Cluster, Namespace: ns, ClusterScoped: rule.Scope == requestset.ScopeCluster, Resource: rule.Group + "/" + rule.Resource, Name: rule.Name, Actions: []string{authz.ActionDestroy}}
				if access.Check(t) != nil || coverage.Limit(access).Check(t) != nil {
					fail(w, r, 403, "DESTROY_BOUNDARY", "当前范围未授予 destroy，无法执行删除。数据可能不可恢复。可先只读取证或评估扩容、备份等替代方式，请联系云平台管理员授权。")
					return
				}
			}
		}
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	if !prepare {
		previous, err := h.control.Store.GetCanonicalExecution(ctx, target.Source)
		if err != nil || previous.ActorID != sess.UserID || previous.RunID != runID || previous.SessionID != sess.ID || previous.CredentialVersion != version {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		prepared, err := executionworker.DecodeOperation(previous.ExecutionSpec)
		if err != nil || !prepared.Prepare || prepared.Command != command || prepared.ClusterID != sess.Cluster {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		view, err := h.runtime.Store.ReadRunExecution(ctx, fence, previous.ExecutionID)
		var receipt struct {
			Confirmed bool `json:"confirmed"`
			ExitCode  *int `json:"exitCode"`
			Result    struct {
				Data struct {
					Requests []model.OperationRequest `json:"requests"`
				} `json:"data"`
			} `json:"resourceResult"`
		}
		if err != nil || view.Status != "succeeded" || view.Result == nil || json.Unmarshal(view.Result.Summary, &receipt) != nil || !receipt.Confirmed || receipt.ExitCode == nil || *receipt.ExitCode != 0 {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		target.Requests = receipt.Result.Data.Requests
		if len(target.Requests) == 0 || len(target.Requests) > operationplan.MaxRequests {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		for _, request := range target.Requests {
			if request.Method == "GET" || store.RedactJSONPayload(request.Body) != request.Body {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			facts, err := target.Check(request.Method, request.URI)
			if err != nil || access.Check(facts) != nil || coverage.Limit(access).Check(facts) != nil {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
		}
	}
	frozen, _ := json.Marshal(target)
	if len(frozen) > 256<<10 {
		fail(w, r, 400, "INVALID_ARGUMENT", "变更计划超过预算")
		return
	}
	digest := store.ExecutionFieldDigest(runID + "\x00" + input.ToolCallID)
	spec := store.ExecutionSpec{ExecutionID: "operation-" + digest, RunID: runID, SessionID: sess.ID, ToolCallID: input.ToolCallID, ActorID: sess.UserID, ToolName: input.Spec.ToolName, ToolVersion: input.Spec.ToolVersion, OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version, ApprovalID: "approval-operation-" + digest, ApprovalKind: "human", Arguments: "{}", Target: string(frozen), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}
	if prepare {
		spec.ApprovalKind = "auto_read"
	}
	raw, _ := json.Marshal(spec)
	spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
	if prepare {
		decision := store.AutoReadDecision{DecisionID: spec.ApprovalID, ExecutionID: spec.ExecutionID, ActorID: spec.ActorID, ToolName: spec.ToolName, ToolVersion: spec.ToolVersion, Policy: store.AutoReadPolicy, ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target), ExpiresAt: time.Now().Add(3 * time.Minute)}
		receipt, err := h.runtime.Store.ProposeRunAutoRead(ctx, requestKey(r, identity, input), fence, spec, decision)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		h.Notify(spec.ExecutorType)
		reply(w, r, 200, receipt.Proposal, nil)
		return
	}
	requests, _ := json.MarshalIndent(target.Requests, "", "  ")
	summary := fmt.Sprintf("风险 %s。确认执行以下实际目标与参数。\n命令 %s\n%s", approval.ClassifyCommand(command), command, requests)
	if approval.ClassifyCommand(command) == model.RiskCritical {
		summary += "\n数据可能不可恢复，请逐次确认。"
	}
	receipt, err := h.runtime.Store.ProposeRunHumanWrite(ctx, requestKey(r, identity, input), fence, spec, summary, "[]")
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	reply(w, r, 200, receipt.Proposal, nil)
}
