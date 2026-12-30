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
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

func (h *Handler) proposeResourceRead(w http.ResponseWriter, r *http.Request, identity Identity, runID string, input proposalInput) {
	args := input.Spec.Arguments
	if input.Generation <= 0 || !token(input.ToolCallID) || input.Spec.ToolVersion != "1" || args.ReadQuery == nil || args.Command != "" || args.Namespace != "" || args.Name != "" || args.Replicas != nil || args.ObservationID != "" || args.EventQuery != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "资源读取参数无效")
		return
	}
	q := *args.ReadQuery
	if q.IncludeUsage || q.PageToken != "" || q.UID != "" || q.Page != 0 || q.ExpiresAt != 0 {
		fail(w, r, 400, "INVALID_ARGUMENT", "不接受客户端声明的观测或游标事实")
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
	if sess.Mode != session.ModeCluster || sess.Cluster == "" {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	q, err = q.Normalize(input.Spec.ToolName, sess.Namespace)
	if err != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "资源、范围或过滤参数无效")
		return
	}
	var policy session.RuntimeChatInput
	if json.Unmarshal([]byte(run.Input), &policy) != nil || q.Disabled(input.Spec.ToolName, func(name string) bool {
		return slices.ContainsFunc(policy.DisabledTools, func(s string) bool { return strings.TrimSpace(s) == name })
	}) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	target := q.Target(input.Spec.ToolName, sess.Cluster)
	access, err := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	if err != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) || sess.Namespace != "" && (target.ClusterScoped || target.Namespace != sess.Namespace) || access.Check(target) != nil || coverage.Limit(access).Check(target) != nil {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	version, err := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	protocolName := input.Spec.ToolName
	if input.Spec.ToolName == "get_logs" {
		read := target
		read.Actions = []string{authz.ActionRead}
		read.Subresource = ""
		if access.Check(read) != nil || coverage.Limit(access).Check(read) != nil {
			runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
			return
		}
		if q.ObservationID == "" {
			protocolName = executionworker.PodLogObserveTool
			q = ktools.RemoteReadQuery{Kind: "Pod", Namespace: q.Namespace, Name: q.Name}
		} else {
			old, err := h.control.Store.GetCanonicalExecution(ctx, q.ObservationID)
			if err != nil || old.RunID != runID || old.SessionID != sess.ID || old.ActorID != sess.UserID || old.CredentialVersion != version {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			observed, err := executionworker.DecodeResourceRead(old.ExecutionSpec)
			if err != nil || observed.Tool != executionworker.PodLogObserveTool || observed.ClusterID != sess.Cluster || observed.Query.Namespace != q.Namespace || observed.Query.Name != q.Name {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			view, err := h.runtime.Store.ReadRunExecution(ctx, fence, old.ExecutionID)
			fact, factErr := h.resourceReadFact(ctx, old)
			var result struct {
				Confirmed      bool `json:"confirmed"`
				ResourceResult *struct {
					Data struct {
						UID                string   `json:"uid"`
						ContainerNames     []string `json:"containerNames"`
						InitContainerNames []string `json:"initContainerNames"`
					}
				} `json:"resourceResult"`
			}
			if err != nil || factErr != nil || !fact.ExpiresAt.After(time.Now()) || view.Status != "succeeded" || view.Result == nil || json.Unmarshal(view.Result.Summary, &result) != nil || !result.Confirmed || fact.PodUID == "" {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			q.UID = fact.PodUID
			containers := fact.ContainerNames
			if q.Container == "" {
				if len(containers) != 1 {
					fail(w, r, 400, "INVALID_ARGUMENT", "多容器 Pod 必须指定容器")
					return
				}
				q.Container = containers[0]
			}
			if !slices.Contains(containers, q.Container) && !slices.Contains(fact.InitContainerNames, q.Container) {
				fail(w, r, 400, "INVALID_ARGUMENT", "指定容器不在已观测 Pod 中")
				return
			}
		}
	}
	if input.Spec.ToolName == "list_resources" {
		q.ExpiresAt = time.Now().Add(5 * time.Minute).Unix()
		if q.Continue != "" {
			old, err := h.control.Store.GetCanonicalExecution(ctx, q.Continue)
			if err != nil || old.ActorID != sess.UserID || old.SessionID != sess.ID || old.RunID != runID || old.CredentialVersion != version {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			previous, err := executionworker.DecodeResourceRead(old.ExecutionSpec)
			if err != nil || previous.Tool != "list_resources" || previous.ClusterID != sess.Cluster || previous.Query.ExpiresAt < time.Now().Unix() || previous.Query.Page >= 49 {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			a, b := q, previous.Query
			a.Continue, a.PageToken, a.Page, a.ExpiresAt = "", "", 0, 0
			b.Continue, b.PageToken, b.Page, b.ExpiresAt = "", "", 0, 0
			if a != b {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			view, err := h.runtime.Store.ReadRunExecution(ctx, fence, old.ExecutionID)
			fact, factErr := h.resourceReadFact(ctx, old)
			var result struct {
				Confirmed     bool   `json:"confirmed"`
				NextPageToken string `json:"nextPageCursor"`
			}
			if err != nil || factErr != nil || view.Status != "succeeded" || view.Result == nil || json.Unmarshal(view.Result.Summary, &result) != nil || !result.Confirmed || result.NextPageToken == "" || fact.NextPageTokenDigest != store.ExecutionFieldDigest(result.NextPageToken) {
				runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
				return
			}
			q.PageToken, q.Page, q.ExpiresAt = result.NextPageToken, previous.Query.Page+1, previous.Query.ExpiresAt
		}
	}
	frozen, _ := json.Marshal(executionworker.ResourceReadTarget{ClusterID: sess.Cluster, Tool: protocolName, Query: q})
	digest := store.ExecutionFieldDigest(runID + "\x00" + input.ToolCallID)
	spec := store.ExecutionSpec{ExecutionID: "resource-" + digest, RunID: runID, SessionID: sess.ID, ToolCallID: input.ToolCallID, ActorID: sess.UserID, ToolName: protocolName, ToolVersion: "1", OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version, ApprovalID: "read-" + digest, ApprovalKind: "auto_read", Arguments: "{}", Target: string(frozen), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]", GoalID: run.GoalID, GoalVersion: run.GoalVersion, StepID: run.StepID}
	// An idempotent retry keeps the first page expiry and its frozen target.
	if prior, err := h.control.Store.GetCanonicalExecution(ctx, spec.ExecutionID); err == nil {
		old, decodeErr := executionworker.DecodeResourceRead(prior.ExecutionSpec)
		if decodeErr == nil {
			old.Query.ExpiresAt = q.ExpiresAt
			if old == (executionworker.ResourceReadTarget{ClusterID: sess.Cluster, Tool: protocolName, Query: q}) {
				spec.Target = prior.Target
			}
		}
	}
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
}

func (h *Handler) resourceReadFact(ctx context.Context, claim *store.CanonicalExecutionClaim) (*model.PodExecObservation, error) {
	source, ok := h.control.Store.(store.GatewayObservationStore)
	if !ok {
		return nil, executioncontrol.ErrAccessDenied
	}
	id := store.GatewayObservationID(claim.ExecutionID, claim.Fence.Generation, store.ExecutionFieldDigest("structured-read\x00"+claim.SpecDigest))
	fact, err := source.GetGatewayObservation(ctx, id)
	if err != nil {
		return nil, err
	}
	if fact.Kind != "resource_read_observation" || fact.ExecutionID != claim.ExecutionID || fact.Generation != claim.Fence.Generation || fact.SpecDigest != claim.SpecDigest || fact.CredentialVersion != claim.CredentialVersion {
		return nil, executioncontrol.ErrAccessDenied
	}
	return fact, nil
}
