package controlapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (h *Handler) runtimeRequest(w http.ResponseWriter, r *http.Request, identity Identity) {
	if h.runtime == nil || h.runtime.Store == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "运行控制服务尚未就绪")
		return
	}
	if strings.HasSuffix(r.URL.Path, "/secret-consumer") || strings.HasSuffix(r.URL.Path, "/secret-delivery") {
		h.runtimeSecretConsumer(w, r, identity)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/internal/v1/runs/"), "/")
	if r.URL.EscapedPath() != r.URL.Path || !token(r.Header.Get("X-Request-ID")) {
		fail(w, r, 400, "INVALID_ARGUMENT", "运行请求标识无效")
		return
	}
	if len(parts) == 1 && parts[0] == "claims" && r.Method == "POST" {
		h.claimRun(w, r, identity)
		return
	}
	if r.Method == http.MethodGet && (len(parts) == 3 || len(parts) == 4 && parts[3] == "output") && parts[1] == "executions" && token(parts[0]) && token(parts[2]) {
		values, err := url.ParseQuery(r.URL.RawQuery)
		generation, parseErr := strconv.ParseInt(values.Get("claimGeneration"), 10, 64)
		if err != nil || parseErr != nil || generation <= 0 || len(values) != 1 || len(values["claimGeneration"]) != 1 {
			fail(w, r, 400, "INVALID_ARGUMENT", "运行代次无效")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		fence := store.RunFence{RunID: parts[0], WorkerID: holderID(identity), Generation: generation}
		if _, err := h.runtime.Authorize(ctx, fence); err != nil {
			runtimeFailure(w, r, err)
			return
		}
		view, err := h.runtime.Store.ReadRunExecution(ctx, fence, parts[2])
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		if len(parts) == 4 {
			h.readExecutionOutput(w, r, ctx, parts[2], view)
			return
		}
		reply(w, r, 200, view, nil)
		return
	}
	if len(parts) != 2 || !token(parts[0]) {
		fail(w, r, 404, "NOT_FOUND", "运行接口不存在")
		return
	}
	runID, action := parts[0], parts[1]
	if r.Method == http.MethodPost && action == "skills" {
		h.readRunSkill(w, r, identity, runID)
		return
	}
	if r.Method == http.MethodPost && action == "executions" {
		h.proposeRunExecution(w, r, identity, runID)
		return
	}
	if r.Method == http.MethodPost && action == "stream" {
		h.runtimeStream(w, r, identity, runID)
		return
	}
	if r.Method == "GET" && action == "checkpoint" {
		values, parseErr := url.ParseQuery(r.URL.RawQuery)
		query, err := strconv.ParseInt(values.Get("claimGeneration"), 10, 64)
		if parseErr != nil || err != nil || query <= 0 || len(values) != 1 || len(values["claimGeneration"]) != 1 {
			fail(w, r, 400, "INVALID_ARGUMENT", "运行代次无效")
			return
		}
		fence := store.RunFence{RunID: runID, WorkerID: holderID(identity), Generation: query}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, err := h.runtime.Authorize(ctx, fence); err != nil {
			runtimeFailure(w, r, err)
			return
		}
		receipt, err := h.runtime.Store.ReadRunCheckpoint(ctx, fence)
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		reply(w, r, 200, map[string]any{"checkpoint": json.RawMessage(receipt.Checkpoint), "cursor": receipt.Cursor, "revision": receipt.Revision}, nil)
		return
	}
	if !token(r.Header.Get("Idempotency-Key")) || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
		fail(w, r, 400, "INVALID_ARGUMENT", "运行写请求无效")
		return
	}
	var input struct {
		Generation       int64                     `json:"claimGeneration"`
		ChatText         *store.RuntimeChatText    `json:"chatText,omitempty"`
		ChatMessage      *store.RuntimeChatMessage `json:"chatMessage,omitempty"`
		CommandID        string                    `json:"commandId,omitempty"`
		LeaseSeconds     int                       `json:"leaseSeconds,omitempty"`
		ExpectedCursor   int64                     `json:"expectedCursor,omitempty"`
		ExpectedRevision *int64                    `json:"expectedRevision,omitempty"`
		Checkpoint       json.RawMessage           `json:"checkpoint,omitempty"`
		WaitReason       string                    `json:"waitReason,omitempty"`
		GoalVersion      *int64                    `json:"goalVersion,omitempty"`
		StepChanges      json.RawMessage           `json:"stepChanges,omitempty"`
		Verification     json.RawMessage           `json:"verification,omitempty"`
		NextCheckAt      *time.Time                `json:"nextCheckAt,omitempty"`
		Deadline         *time.Time                `json:"deadline,omitempty"`
		BudgetUsed       *int                      `json:"budgetUsed,omitempty"`
		Status           string                    `json:"status,omitempty"`
		Summary          string                    `json:"summary,omitempty"`
		EvidenceRefs     []string                  `json:"evidenceRefs,omitempty"`
	}
	limit := int64(32 << 10)
	if action == "checkpoint" && r.Method == http.MethodPut {
		limit = 2 << 20
	}
	if !decodeLimit(w, r, &input, limit) {
		return
	}
	if input.CommandID != "" && (action != "checkpoint" || input.CommandID != r.Header.Get("Idempotency-Key")) {
		fail(w, r, 400, "INVALID_ARGUMENT", "检查点 commandId 必须与 Idempotency-Key 一致")
		return
	}
	if input.ChatText != nil && (action != "checkpoint" || !token(input.ChatText.MessageID) || !token(input.ChatText.PartID)) {
		fail(w, r, 400, "INVALID_ARGUMENT", "正文检查点标识无效")
		return
	}
	if input.ChatMessage != nil && (input.ChatText != nil || action != "checkpoint" || !token(input.ChatMessage.MessageID)) {
		fail(w, r, 400, "INVALID_ARGUMENT", "消息检查点标识或类型无效")
		return
	}
	if input.Generation <= 0 || input.ExpectedCursor < 0 || input.ExpectedRevision != nil && (*input.ExpectedRevision <= 0 || action != "checkpoint") ||
		input.GoalVersion != nil && (*input.GoalVersion <= 0 || action != "checkpoint") ||
		input.BudgetUsed != nil && (*input.BudgetUsed < 0 || action != "checkpoint") {
		fail(w, r, 400, "INVALID_ARGUMENT", "运行代次、游标、目标版本或修订号无效")
		return
	}
	if !(action == "lease" && r.Method == "POST" || action == "checkpoint" && r.Method == "PUT" || action == "completion" && r.Method == "POST") {
		fail(w, r, 405, "METHOD_NOT_ALLOWED", "运行方法不支持")
		return
	}
	key := requestKey(r, identity, input)
	fence := store.RunFence{RunID: runID, WorkerID: holderID(identity), Generation: input.Generation}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	// Authorize before replay as checkpoints and results may contain user data.
	_, err := h.runtime.Authorize(ctx, fence)
	if err != nil {
		// A terminal completion can replay its own immutable receipt after the
		// transaction has released the run lease. Other operations remain fenced.
		if (action == "completion" || action == "checkpoint") && errors.Is(err, store.ErrRunClaimConflict) {
			{
				reader := h.runtime.Store
				receipt, readErr := reader.ReadExecutionRequest(ctx, key)
				if readErr == nil && receipt != nil {
					runtimeReply(w, r, receipt)
					return
				}
				if readErr != nil {
					runtimeFailure(w, r, readErr)
					return
				}
			}
		}
		runtimeFailure(w, r, err)
		return
	}
	var receipt *store.ControlAPIReceipt
	switch action {
	case "lease":
		if input.LeaseSeconds == 0 {
			input.LeaseSeconds = 30
		}
		if input.LeaseSeconds < 10 || input.LeaseSeconds > 120 {
			fail(w, r, 400, "INVALID_ARGUMENT", "运行租期无效")
			return
		}
		receipt, err = h.runtime.Store.RenewRunRequest(ctx, key, fence, time.Duration(input.LeaseSeconds)*time.Second)
	case "checkpoint":
		if input.ExpectedRevision != nil {
			fence.ExpectedRevision = *input.ExpectedRevision
		}
		if !json.Valid(input.Checkpoint) {
			fail(w, r, 400, "INVALID_ARGUMENT", "检查点无效")
			return
		}
		if len(input.StepChanges) > 0 && !json.Valid(input.StepChanges) || len(input.Verification) > 0 && !json.Valid(input.Verification) {
			fail(w, r, 400, "INVALID_ARGUMENT", "步骤变更或验证结果无效")
			return
		}
		switch input.WaitReason {
		case "", "approval", "input":
		case "observation":
			if input.NextCheckAt == nil && input.Deadline == nil {
				fail(w, r, 400, "INVALID_ARGUMENT", "等待观测必须指定观察时刻或截止时间")
				return
			}
		default:
			fail(w, r, 400, "INVALID_ARGUMENT", "等待原因不支持")
			return
		}
		for _, ref := range input.EvidenceRefs {
			if !token(ref) {
				fail(w, r, 400, "INVALID_ARGUMENT", "证据引用无效")
				return
			}
		}
		options := store.RunCheckpointInput{
			ExpectedCursor: input.ExpectedCursor, Checkpoint: store.RedactJSONPayload(string(input.Checkpoint)), ChatText: input.ChatText, ChatMessage: input.ChatMessage,
			StepChanges: input.StepChanges, EvidenceRefs: input.EvidenceRefs, Verification: input.Verification,
			WaitReason: input.WaitReason, NextCheckAt: input.NextCheckAt, Deadline: input.Deadline, BudgetUsed: input.BudgetUsed,
		}
		if input.GoalVersion != nil {
			options.GoalVersion = *input.GoalVersion
		}
		receipt, err = h.runtime.Store.WriteRunCheckpointOptions(ctx, key, fence, options)
	case "completion":
		for _, ref := range input.EvidenceRefs {
			if !token(ref) {
				fail(w, r, 400, "INVALID_ARGUMENT", "证据引用无效")
				return
			}
		}
		receipt, err = h.runtime.Store.CompleteRunRequest(ctx, key, fence, input.ExpectedCursor, input.Status, input.Summary, input.EvidenceRefs)
	}
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	runtimeReply(w, r, receipt)
}
func runtimeReply(w http.ResponseWriter, r *http.Request, receipt *store.ControlAPIReceipt) {
	reply(w, r, 200, map[string]any{"status": receipt.Status, "revision": receipt.Revision, "cursor": receipt.Cursor, "leaseUntil": receipt.LeaseUntil}, nil)
}
func (h *Handler) claimRun(w http.ResponseWriter, r *http.Request, identity Identity) {
	if !token(r.Header.Get("Idempotency-Key")) || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" {
		fail(w, r, 400, "INVALID_ARGUMENT", "运行领取请求无效")
		return
	}
	var input struct {
		WorkerID     string   `json:"workerId"`
		Capabilities []string `json:"capabilities"`
		LeaseSeconds int      `json:"leaseSeconds"`
		WaitSeconds  *int     `json:"waitSeconds,omitempty"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.WorkerID != identity.Instance {
		fail(w, r, 403, "PERMISSION_DENIED", "运行持有者与服务身份不匹配")
		return
	}
	if len(input.Capabilities) != 1 || (input.Capabilities[0] != "agent.v1" && input.Capabilities[0] != "agent.general.v1" && input.Capabilities[0] != "agent.chat.v1" && input.Capabilities[0] != "agent.chat.skills.v1") {
		fail(w, r, 400, "INVALID_ARGUMENT", "运行能力版本不支持")
		return
	}
	if input.LeaseSeconds == 0 {
		input.LeaseSeconds = 30
	}
	if input.WaitSeconds == nil {
		seconds := 20
		input.WaitSeconds = &seconds
	}
	if input.LeaseSeconds < 10 || input.LeaseSeconds > 120 || *input.WaitSeconds < 0 || *input.WaitSeconds > 20 {
		fail(w, r, 400, "INVALID_ARGUMENT", "运行领取时间参数无效")
		return
	}
	key := requestKey(r, identity, input)
	deadline := time.Now().Add(time.Duration(*input.WaitSeconds) * time.Second)
	for r.Context().Err() == nil {
		wake := h.subscribe("runtime")
		if _, ok := h.authenticate(w, r); !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		receipt, err := h.runtime.Store.ClaimRunRequest(ctx, key, holderID(identity), time.Duration(input.LeaseSeconds)*time.Second, !time.Now().Before(deadline), input.Capabilities[0])
		cancel()
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			runtimeFailure(w, r, err)
			return
		}
		if receipt != nil {
			if receipt.StatusCode == 204 {
				reply(w, r, 204, nil, nil)
				return
			}
			run := receipt.Run
			if run == nil {
				fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "运行领取回执不可用")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			_, err := h.runtime.Authorize(ctx, run.Fence)
			cancel()
			if err != nil {
				runtimeFailure(w, r, err)
				return
			}
			ownerType, ownerID := "task", run.TaskID
			if ownerID == "" {
				ownerType, ownerID = "session", run.SessionID
			}
			data := map[string]any{"runId": run.RunID, "claimGeneration": run.Fence.Generation, "leaseUntil": run.LeaseUntil, "revision": run.Revision, "ownerType": ownerType, "ownerId": ownerID, "input": json.RawMessage(run.Input), "modelId": run.ModelID, "skills": json.RawMessage(run.Skills), "goalId": run.GoalID, "goalVersion": run.GoalVersion, "stepId": run.StepID, "budgetUsed": run.BudgetUsed}
			if run.RecoveryReason != "" {
				data["recoveryReason"] = run.RecoveryReason
			}
			reply(w, r, 200, data, nil)
			return
		}
		if !h.waitForChange(w, r, wake, deadline) {
			return
		}
	}
}
func runtimeFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrSecretConsumerNotReady) {
		fail(w, r, 425, "CONSUMER_NOT_READY", "等待当前轮接收通道")
		return
	}
	if errors.Is(err, executioncontrol.ErrAccessDenied) {
		fail(w, r, 403, "PERMISSION_DENIED", "当前运行的访问资格已改变")
		return
	}
	if errors.Is(err, store.ErrRunClaimConflict) || errors.Is(err, store.ErrActiveRunConflict) || errors.Is(err, store.ErrGoalVersionConflict) {
		fail(w, r, 409, "REVISION_CONFLICT", "运行状态、代次、目标版本或检查点已改变")
		return
	}
	storeFailure(w, r, err)
}
