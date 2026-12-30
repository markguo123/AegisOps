package controlapi

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"slices"
	"strings"
	"time"
)

func (h *Handler) proposeSecretRead(w http.ResponseWriter, r *http.Request, id Identity, runID string, in proposalInput) {
	a := in.Spec.Arguments
	info := in.Spec.ToolName == "get_secret_info"
	if in.Generation <= 0 || !token(in.ToolCallID) || in.Spec.ToolVersion != "1" || a.Secret == nil || a.Create != nil || a.Operation != nil || a.ReadQuery != nil || a.ScanQuery != nil || a.Namespace != "" || a.Name != "" || a.Command != "" || a.Replicas != nil || a.EventQuery != nil || a.ObservationID != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "Secret 参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	f := store.RunFence{RunID: runID, WorkerID: holderID(id), Generation: in.Generation}
	run, e := h.runtime.Authorize(ctx, f)
	if e != nil {
		runtimeFailure(w, r, e)
		return
	}
	if run.TaskID != "" || run.SessionID == "" || run.TurnID == "" {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	sess, e := h.runtime.Store.Sessions().Get(ctx, run.SessionID)
	if e != nil {
		runtimeFailure(w, r, e)
		return
	}
	q, e := a.Secret.Normalize(info, sess.Namespace)
	var policy session.RuntimeChatInput
	if e != nil || sess.Mode != session.ModeCluster || sess.Cluster == "" || !info && len(q.Keys) != 1 {
		fail(w, r, 400, "INVALID_ARGUMENT", "Secret 目标或逐 key 参数无效")
		return
	}
	if json.Unmarshal([]byte(run.Input), &policy) != nil || slices.Contains(policy.DisabledTools, in.Spec.ToolName) || !info && !secretread.Enabled(h.control.SecretAccess) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	t := secretread.Target{ClusterID: sess.Cluster, Info: info, Query: q}
	access, e := h.runtime.Authorizer.EffectiveAccess(ctx, sess.UserID, sess.Cluster)
	var coverage authz.Coverage
	if e != nil || json.Unmarshal(sess.Coverage, &coverage) != nil || !coverage.CoveredBy(access) || sess.Namespace != "" && sess.Namespace != q.Namespace || access.Check(t.Access()) != nil || coverage.Limit(access).Check(t.Access()) != nil {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	version, e := h.control.Versions.ExecutionVersion(ctx, sess.Cluster)
	if e != nil {
		runtimeFailure(w, r, e)
		return
	}
	frozen, _ := json.Marshal(t)
	digest := store.ExecutionFieldDigest(runID + "\x00" + in.ToolCallID)
	spec := store.ExecutionSpec{ExecutionID: "secret-" + digest, RunID: runID, SessionID: sess.ID, ToolCallID: in.ToolCallID, ActorID: sess.UserID, ToolName: in.Spec.ToolName, ToolVersion: "1", OriginType: "session", OriginID: sess.ID, ExecutorType: "cluster_tool", CredentialVersion: version, ApprovalID: "approval-secret-" + digest, ApprovalKind: "human", Arguments: "{}", Target: string(frozen), IdentityRef: "{}", OutputPolicy: "{}", ContentRefs: "[]"}
	if info {
		spec.ApprovalKind = "auto_read"
	}
	raw, _ := json.Marshal(spec)
	spec.SpecDigest = store.ExecutionFieldDigest(string(raw))
	var receipt *store.ControlAPIReceipt
	if info {
		receipt, e = h.runtime.Store.ProposeRunAutoRead(ctx, requestKey(r, id, in), f, spec, store.AutoReadDecision{DecisionID: spec.ApprovalID, ExecutionID: spec.ExecutionID, ActorID: spec.ActorID, ToolName: spec.ToolName, ToolVersion: spec.ToolVersion, Policy: store.AutoReadPolicy, ArgumentsDigest: store.ExecutionFieldDigest("{}"), TargetDigest: store.ExecutionFieldDigest(spec.Target), ExpiresAt: time.Now().Add(2 * time.Minute)})
	} else {
		summary := "确认读取 Secret " + q.Namespace + "/" + q.Name + "，key=" + strings.Join(q.Keys, ",") + "，操作=" + q.Operation + "。原因 " + q.Reason + "。明文仅进入当前轮紧接着的一次模型请求，外部模型服务商可能看见该值。"
		receipt, e = h.runtime.Store.ProposeRunHumanWrite(ctx, requestKey(r, id, in), f, spec, summary, "[]")
	}
	if e != nil {
		runtimeFailure(w, r, e)
		return
	}
	h.Notify(spec.ExecutorType)
	reply(w, r, 200, receipt.Proposal, nil)
}
func (h *Handler) runtimeSecretConsumer(w http.ResponseWriter, r *http.Request, id Identity) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/internal/v1/runs/"), "/")
	if len(parts) != 2 || !token(parts[0]) || r.Method != "POST" || r.URL.RawQuery != "" || !token(r.Header.Get("Idempotency-Key")) {
		fail(w, r, 400, "INVALID_ARGUMENT", "临时通道绑定无效")
		return
	}
	var in struct {
		Generation  int64  `json:"claimGeneration"`
		ExecutionID string `json:"executionId"`
		PublicKey   string `json:"publicKey"`
	}
	if !decode(w, r, &in) {
		return
	}
	if _, e := secretread.PublicKey(in.PublicKey); e != nil {
		fail(w, r, 400, "INVALID_ARGUMENT", "临时公钥无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	f := store.RunFence{RunID: parts[0], WorkerID: holderID(id), Generation: in.Generation}
	run, e := h.runtime.Authorize(ctx, f)
	if e != nil {
		runtimeFailure(w, r, e)
		return
	}
	claim, e := h.control.Store.GetCanonicalExecution(ctx, in.ExecutionID)
	if e != nil || claim.RunID != run.RunID || claim.SessionID != run.SessionID {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	target, e := executionworker.DecodeSecretRead(claim.ExecutionSpec)
	if e != nil || target.Info || !secretread.Enabled(h.control.SecretAccess) {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	if e = h.runtime.Authorizer.Authorize(ctx, claim.ActorID, target.Access()); e != nil {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	version, versionErr := h.control.Versions.ExecutionVersion(ctx, target.ClusterID)
	if versionErr != nil || version != claim.CredentialVersion {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	approval, e := h.control.Store.GetApproval(ctx, claim.ApprovalID)
	if e != nil || approval.Status != "approved" {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	source, ok := h.control.Store.(store.SecretConsumerStore)
	if !ok {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "临时通道未就绪")
		return
	}
	if parts[1] == "secret-consumer" {
		e = source.RegisterSecretConsumer(ctx, f, model.SecretConsumer{ExecutionID: claim.ExecutionID, RunID: run.RunID, Holder: f.WorkerID, Generation: f.Generation, PublicKey: in.PublicKey, ExpiresAt: time.Now().Add(90 * time.Second)})
		if e != nil {
			runtimeFailure(w, r, e)
			return
		}
		reply(w, r, 200, secretread.Delivery{}, nil)
		return
	}
	consumer, e := source.GetSecretConsumer(ctx, claim.ExecutionID)
	if e != nil || consumer.PublicKey != in.PublicKey || consumer.Holder != f.WorkerID || consumer.Generation != f.Generation {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	facts, ok := h.control.Store.(store.GatewayObservationStore)
	if !ok {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	requestID := store.ExecutionFieldDigest("secret-delivery\x00" + claim.SpecDigest + "\x00" + in.PublicKey)
	fact, e := facts.GetGatewayObservation(ctx, store.GatewayObservationID(claim.ExecutionID, claim.Fence.Generation, requestID))
	if e != nil || fact.Kind != "secret_delivery_observation" || fact.SecretDelivery == nil || fact.SpecDigest != claim.SpecDigest || fact.CredentialVersion != claim.CredentialVersion {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	var delivery secretread.Delivery
	if json.Unmarshal(*fact.SecretDelivery, &delivery) != nil || delivery.Recipient != in.PublicKey {
		runtimeFailure(w, r, executioncontrol.ErrAccessDenied)
		return
	}
	if e = source.ConsumeSecretConsumer(ctx, f, claim.ExecutionID, in.PublicKey); e != nil {
		runtimeFailure(w, r, e)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, r, 200, delivery, nil)
}
