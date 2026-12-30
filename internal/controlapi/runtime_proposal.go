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
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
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
	var input proposalInput
	if !decode(w, r, &input) {
		return
	}
	if secretread.Name(input.Spec.ToolName) {
		h.proposeSecretRead(w, r, identity, runID, input)
		return
	}
	if input.Spec.Arguments.Secret != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "Secret 参数入口不匹配")
		return
	}
	if input.Spec.ToolName == "create_validate" || input.Spec.ToolName == "create_resource" {
		h.proposeCreate(w, r, identity, runID, input)
		return
	}
	if input.Spec.Arguments.Create != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "该入口不接受创建参数")
		return
	}
	if input.Spec.ToolName == operationplan.PrepareTool || input.Spec.ToolName == "kubectl" && input.Spec.ToolVersion == operationplan.Version {
		h.proposeOperation(w, r, identity, runID, input)
		return
	}
	if input.Spec.Arguments.Operation != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "该版本不接受变更参数")
		return
	}
	if scanread.Name(input.Spec.ToolName) {
		h.proposeScanRead(w, r, identity, runID, input)
		return
	}
	if input.Spec.Arguments.ScanQuery != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "该入口不接受扫描参数")
		return
	}
	if ktools.RemoteReadName(input.Spec.ToolName) {
		h.proposeResourceRead(w, r, identity, runID, input)
		return
	}
	if input.Spec.Arguments.ReadQuery != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "该版本不接受资源读取参数")
		return
	}
	if input.Spec.ToolName == executionworker.KubectlToolName && input.Spec.ToolVersion == executionworker.KubectlReadVersion {
		h.proposeControlledRead(w, r, identity, runID, input)
		return
	}
	scope := input.Spec.Arguments
	exec := input.Spec.ToolName == "kubectl"
	command, matched, parseErr := cmdplan.ParseKubectlExec(scope.Command)
	if exec {
		scope.Namespace, scope.Name = command.Namespace, command.Pod
	}
	scale := input.Spec.ToolName == "scale_deployment"
	podEvents := input.Spec.ToolName == "get_events"
	podList := input.Spec.ToolName == "get_pods"
	pod := podList || input.Spec.ToolName == "get_pod"
	valid := (pod || input.Spec.ToolName == "get_deployment") && scope.Replicas == nil && scope.ObservationID == ""
	if podEvents {
		valid = scope.Replicas == nil && ((scope.Name == "" && scope.ObservationID == "") || (scope.Name != "" && token(scope.ObservationID)))
	}
	if scale {
		valid = scope.Replicas != nil && *scope.Replicas >= 0 && token(scope.ObservationID)
	}
	if exec {
		valid = matched && parseErr == nil && scope.Replicas == nil && (scope.ObservationID == "" || token(scope.ObservationID)) && input.Spec.Arguments.Namespace == "" && input.Spec.Arguments.Name == ""
	} else if scope.Command != "" {
		valid = false
	}
	if scope.EventQuery != nil {
		_, _, err := scope.EventQuery.Filter(time.Time{})
		valid = valid && podEvents && scope.ObservationID == "" && err == nil && (scope.EventQuery.UID == "" || token(scope.EventQuery.UID))
	}
	if input.Generation <= 0 || !token(input.ToolCallID) ||
		!valid || (exec && input.Spec.ToolVersion != "2") || (!exec && input.Spec.ToolVersion != "1") ||
		(len(validation.IsDNS1123Label(scope.Namespace)) != 0 && !(podList && scope.Namespace == "*")) || (len(validation.IsDNS1123Subdomain(scope.Name)) != 0 && !(podEvents && scope.Name == "")) {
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
	var policy session.RuntimeChatInput
	if json.Unmarshal([]byte(run.Input), &policy) != nil || slices.ContainsFunc(policy.DisabledTools, func(tool string) bool {
		tool = strings.TrimSpace(tool)
		return tool == input.Spec.ToolName ||
			(tool == "get_resource" && (input.Spec.ToolName == "get_pod" || input.Spec.ToolName == "get_deployment" || scale || podEvents && scope.ObservationID != "")) ||
			(tool == "list_resources" && podList) ||
			(scale && tool == "get_deployment") || (podEvents && scope.ObservationID != "" && tool == "get_pod")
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
	group, resource, kind := "apps", "deployments", "Deployment"
	if pod || exec {
		group, resource, kind = "", "pods", "Pod"
	}
	name := scope.Name
	if podEvents {
		group, resource, kind = "", "events", "Event"
	}
	if podList || podEvents {
		name = ""
	}
	target := authz.Target{ClusterID: sess.Cluster, Namespace: scope.Namespace, Resource: group + "/" + resource, Name: name, Actions: []string{authz.ActionRead}}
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
	if exec {
		operate := target
		operate.Subresource, operate.Actions = "exec", []string{authz.ActionOperate}
		if access.Check(operate) != nil || coverage.Limit(access).Check(operate) != nil {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		if !h.control.ValidPodExecCommand(command) {
			fail(w, r, 403, "POLICY_DENIED", "命令命中禁止策略，或长度、敏感参数不符合安全存储要求，无法保存用于派发。命令未执行，也未提交审批；请缩小命令或去除敏感参数后重新发起。")
			return
		}
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	fields := map[string]string{
		"clusterId": sess.Cluster, "namespace": scope.Namespace, "name": name,
		"kind": kind, "group": group, "resource": resource,
	}
	if podList {
		fields["prefix"] = scope.Name
	}
	if podEvents && scope.ObservationID != "" {
		podFields := map[string]string{"clusterId": sess.Cluster, "namespace": scope.Namespace, "kind": "Pod", "group": "", "resource": "pods", "name": scope.Name}
		if err := h.bindObjectObservation(ctx, fence, scope.ObservationID, version, "get_pod", podFields); err != nil {
			runtimeFailure(w, r, err)
			return
		}
		if !token(podFields["uid"]) {
			runtimeFailure(w, r, store.ErrRunClaimConflict)
			return
		}
		fields["involvedUid"], fields["involvedName"] = podFields["uid"], scope.Name
	}
	if scale {
		if err := h.bindObjectObservation(ctx, fence, scope.ObservationID, version, "get_deployment", fields); err != nil {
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
	if exec {
		if scope.ObservationID == "" {
			spec.ExecutionID, spec.ApprovalID = "observe-"+callDigest, "read-observe-"+callDigest
			spec.ToolName, spec.ToolCallID = executionworker.PodExecObserveTool, input.ToolCallID+".observe"
			spec.ToolVersion = "1"
			target := model.PodExecObserveTarget{ClusterID: sess.Cluster, Namespace: command.Namespace, Name: command.Pod, Container: command.Container, ArgvDigest: cmdplan.ArgvDigest(command.Argv), Verb: "create", ToolCallID: input.ToolCallID}
			rawTarget, _ := json.Marshal(target)
			spec.Target = string(rawTarget)
			raw, _ := json.Marshal(spec)
			spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
			decision := store.AutoReadDecision{DecisionID: spec.ApprovalID, ExecutionID: spec.ExecutionID, ActorID: spec.ActorID, ToolName: spec.ToolName, ToolVersion: spec.ToolVersion, Policy: store.AutoReadPolicy, ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target), ExpiresAt: time.Now().UTC().Add(2 * time.Minute)}
			receipt, err := h.runtime.Store.ProposeRunAutoRead(ctx, requestKey(r, identity, input), fence, spec, decision)
			if err != nil {
				runtimeFailure(w, r, err)
				return
			}
			h.Notify(spec.ExecutorType)
			reply(w, r, 200, receipt.Proposal, nil)
			return
		}
		spec.ExecutionID, spec.ApprovalID = "exec-"+callDigest, "approval-"+callDigest
		spec.Target = sess.Cluster
		if saved, err := h.control.Store.ReadExecutionRequest(ctx, requestKey(r, identity, input)); err != nil {
			runtimeFailure(w, r, err)
			return
		} else if saved != nil {
			reply(w, r, 200, saved.Proposal, nil)
			return
		}
		frozen, preview, err := h.control.PrepareRunPodExec(ctx, spec, command, scope.ObservationID)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		receipt, err := h.runtime.Store.ProposeRunHumanWrite(ctx, requestKey(r, identity, input), fence, *frozen, "在业务容器内执行命令。命令可能修改文件或访问容器可用的凭据和服务。\n"+preview, "[]")
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		reply(w, r, http.StatusOK, receipt.Proposal, nil)
		return
	}
	if scale {
		spec.ExecutionID = "scale-" + callDigest
		spec.ApprovalID, spec.ApprovalKind = "approval-"+callDigest, "human"
		spec.Arguments = fmt.Sprintf(`{"replicas":%d}`, *scope.Replicas)
	}
	if scope.EventQuery != nil {
		args, err := json.Marshal(struct {
			EventQuery *model.KubernetesEventQuery `json:"eventQuery"`
		}{scope.EventQuery})
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		spec.Arguments = string(args)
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
	h.Notify(spec.ExecutorType)
	reply(w, r, http.StatusOK, receipt.Proposal, nil)
}

// Bind dependent proposals only to an observation made by the Worker in this run.
func (h *Handler) bindObjectObservation(ctx context.Context, fence store.RunFence, id, version, tool string, fields map[string]string) error {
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
	if source.ToolName != tool || source.ToolVersion != "1" || source.CredentialVersion != version ||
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

// proposalInput 是运行时执行提议的稳定解码目标，v1/v2/v3 共用同一外层结构。
type proposalInput struct {
	Generation int64  `json:"claimGeneration"`
	ToolCallID string `json:"toolCallId"`
	Spec       struct {
		ToolName    string `json:"toolName"`
		ToolVersion string `json:"toolVersion"`
		Arguments   struct {
			Secret        *secretread.Query           `json:"secret,omitempty"`
			Create        *operationplan.CreateQuery  `json:"create,omitempty"`
			Operation     *operationplan.Proposal     `json:"operation,omitempty"`
			ScanQuery     *scanread.Query             `json:"scanQuery,omitempty"`
			ReadQuery     *ktools.RemoteReadQuery     `json:"readQuery,omitempty"`
			Namespace     string                      `json:"namespace"`
			Name          string                      `json:"name"`
			Command       string                      `json:"command,omitempty"`
			Replicas      *int32                      `json:"replicas,omitempty"`
			ObservationID string                      `json:"observationId,omitempty"`
			EventQuery    *model.KubernetesEventQuery `json:"eventQuery,omitempty"`
		} `json:"arguments"`
	} `json:"executionSpec"`
}
