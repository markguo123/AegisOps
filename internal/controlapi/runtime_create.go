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
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/manifestx"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func (h *Handler) proposeCreate(w http.ResponseWriter, r *http.Request, identity Identity, runID string, input proposalInput) {
	a := input.Spec.Arguments
	if !h.control.CreateConfig.Enabled {
		fail(w, r, 403, "POLICY_DENIED", "资源创建当前未启用")
		return
	}
	if input.Generation <= 0 || !token(input.ToolCallID) || input.Spec.ToolVersion != "1" || a.Create == nil || a.Operation != nil || a.ReadQuery != nil || a.ScanQuery != nil || a.Command != "" || a.Namespace != "" || a.Name != "" || a.Replicas != nil || a.ObservationID != "" || a.EventQuery != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "创建参数无效")
		return
	}
	query := *a.Create
	prepare := input.Spec.ToolName == "create_validate"
	if prepare && query.Mode != "dry_run" || !prepare && query.Mode != "apply" || !prepare && !token(query.ProposalID) || query.TimeoutSeconds < 0 || query.TimeoutSeconds > 120 {
		fail(w, r, 400, "INVALID_ARGUMENT", "创建阶段、提案或超时无效")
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
	if run.TaskID != "" || sess.Mode != session.ModeCluster || json.Unmarshal([]byte(run.Input), &policy) != nil || slices.ContainsFunc(policy.DisabledTools, func(name string) bool { return strings.TrimSpace(name) == "create_resource" }) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	access, err := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	if err != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	cfg := h.control.CreateConfig
	create := &operationplan.CreateSpec{Manifest: query.Manifest, Policy: manifestx.Policy{DenyKinds: cfg.DenyKinds, AllowKinds: cfg.AllowKinds, ClusterKinds: cfg.ClusterKinds}, Limits: manifestx.Limits{MaxObjects: cfg.MaxObjectsPerCall, MaxBytes: cfg.MaxManifestBytes}, SecretAccess: h.control.SecretAccess, Verify: query.Verify, TimeoutSeconds: query.TimeoutSeconds, ExpiresAt: time.Now().Add(15 * time.Minute).Unix()}
	target := operationplan.Target{ClusterID: sess.Cluster, Namespace: sess.Namespace, Command: "create_resource", Prepare: prepare, Create: create, Source: query.ProposalID}
	if !prepare {
		old, err := h.control.Store.GetCanonicalExecution(ctx, query.ProposalID)
		if err != nil || old.ActorID != sess.UserID || old.SessionID != sess.ID || old.CredentialVersion != version {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		previous, err := executionworker.DecodeOperation(old.ExecutionSpec)
		if err != nil || !previous.Prepare || previous.Create == nil || previous.ClusterID != sess.Cluster || previous.Create.ExpiresAt < time.Now().Unix() {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		if create.Manifest == "" {
			create.Manifest = previous.Create.Manifest
		}
		_, canonical, err := create.Parse(sess.Namespace)
		if err != nil || canonical != previous.Create.Manifest {
			fail(w, r, 403, "POLICY_DENIED", "清单与已验证提案不一致，请重新预演")
			return
		}
		history, ok := h.control.Store.(interface {
			ReadCompletedExecution(context.Context, string) (*store.ExecutionView, error)
		})
		if !ok {
			fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "提案结果读取不可用")
			return
		}
		receipt, err := history.ReadCompletedExecution(ctx, query.ProposalID)
		var proof struct {
			Confirmed bool `json:"confirmed"`
			ExitCode  *int `json:"exitCode"`
			Result    struct {
				Data struct {
					Requests []model.OperationRequest `json:"requests"`
				} `json:"data"`
			} `json:"resourceResult"`
		}
		if err != nil || receipt.Status != "succeeded" || receipt.Result == nil || json.Unmarshal(receipt.Result.Summary, &proof) != nil || !proof.Confirmed || proof.ExitCode == nil || *proof.ExitCode != 0 {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		target.Requests = proof.Result.Data.Requests
	}
	objects, canonical, err := create.Parse(sess.Namespace)
	if err != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", err.Error())
		return
	}
	create.Manifest = canonical
	var subjects []approval.CreateSubject
	for _, object := range objects {
		t := authz.Target{ClusterID: sess.Cluster, Namespace: object.Namespace, ClusterScoped: object.Scope == manifestx.ScopeCluster, Resource: object.GVR.Group + "/" + object.GVR.Resource, Name: object.Name, Actions: []string{authz.ActionOperate}}
		if sess.Namespace != "" && (t.ClusterScoped || t.Namespace != sess.Namespace) {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		if access.Check(target.AuthorizationTarget(t)) != nil || coverage.Limit(access).Check(target.AuthorizationTarget(t)) != nil {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		read := t
		read.Actions = []string{authz.ActionRead}
		target.Allowed = append(target.Allowed, read, t)
		subjects = append(subjects, approval.CreateSubject{Group: object.GVK.Group, Kind: object.Kind, Scope: string(object.Scope), Namespace: object.Namespace, Dangerous: object.Dangerous, Unknown: object.UnknownKind, Secret: object.IsSecret(), DryRun: prepare, Denied: object.HasFinding(manifestx.CodeDeniedKind), NotAllowed: object.HasFinding(manifestx.CodeKindNotAllowed), ClusterKindDenied: object.HasFinding(manifestx.CodeClusterKindDenied)})
	}
	if !prepare {
		if len(target.Requests) != len(objects) {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		for i, request := range target.Requests {
			if objects[i].IsSecret() { // Secret bodies in ordinary receipts are intentionally redacted. Reuse only the immutable, policy-validated placeholder template.
				body, _ := json.Marshal(objects[i].Content())
				request.Body = string(body)
				target.Requests[i].Body = request.Body
			}
			var object map[string]any
			if request.Method != "POST" || json.Unmarshal([]byte(request.Body), &object) != nil || manifestx.Fingerprint(object) != objects[i].Fingerprint {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
		}
		guard := approval.CodeGuard(approval.GuardRequest{Subjects: subjects, DryRunVerified: true})
		if guard.Denied() {
			fail(w, r, 403, "POLICY_DENIED", "创建未通过现有安全门禁")
			return
		}
	}
	digest := store.ExecutionFieldDigest(runID + "\x00" + input.ToolCallID)
	executionID := "create-" + digest
	if existing, err := h.control.Store.GetCanonicalExecution(ctx, executionID); err == nil {
		if old, err := executionworker.DecodeOperation(existing.ExecutionSpec); err == nil && old.Create != nil {
			create.ExpiresAt = old.Create.ExpiresAt
		}
	}
	frozen, _ := json.Marshal(target)
	if len(frozen) > 256<<10 {
		fail(w, r, 400, "INVALID_ARGUMENT", "创建计划超过预算")
		return
	}
	spec := store.ExecutionSpec{ExecutionID: executionID, RunID: runID, SessionID: sess.ID, ToolCallID: input.ToolCallID, ActorID: sess.UserID, ToolName: input.Spec.ToolName, ToolVersion: "1", OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version, ApprovalID: "approval-create-" + digest, ApprovalKind: "human", Arguments: "{}", Target: string(frozen), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}
	if prepare {
		spec.ApprovalKind = "auto_read"
	}
	raw, _ := json.Marshal(spec)
	spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
	if prepare {
		decision := store.AutoReadDecision{DecisionID: spec.ApprovalID, ExecutionID: executionID, ActorID: spec.ActorID, ToolName: spec.ToolName, ToolVersion: spec.ToolVersion, Policy: store.AutoReadPolicy, ArgumentsDigest: store.ExecutionFieldDigest(spec.Arguments), TargetDigest: store.ExecutionFieldDigest(spec.Target), ExpiresAt: time.Now().Add(3 * time.Minute)}
		receipt, err := h.runtime.Store.ProposeRunAutoRead(ctx, requestKey(r, identity, input), fence, spec, decision)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		h.Notify(spec.ExecutorType)
		reply(w, r, 200, receipt.Proposal, nil)
		return
	}
	risk := approval.CreateSubjectRisk(subjects)
	receipt, err := h.runtime.Store.ProposeRunHumanWrite(ctx, requestKey(r, identity, input), fence, spec, fmt.Sprintf("创建风险 %s。确认以下已预演的清单与目标。\n%s", risk.Level, canonical), "[]")
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	var prompts []model.CreateSecretInput
	for _, object := range objects {
		for _, key := range object.SecretKeys {
			if key.Ask {
				prompts = append(prompts, model.CreateSecretInput{ExecutionID: executionID, SessionID: sess.ID, ActorID: sess.UserID, Namespace: object.Namespace, Name: object.Name, Key: key.Key})
			}
		}
	}
	if len(prompts) > 0 {
		source, ok := h.control.Store.(store.CreateInputStore)
		if !ok {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		if err := source.EnsureCreateInputs(ctx, executionID, prompts); err != nil {
			runtimeFailure(w, r, err)
			return
		}
	}
	reply(w, r, 200, receipt.Proposal, nil)
}
