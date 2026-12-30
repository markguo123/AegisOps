package controlapi

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type Config struct {
	RuntimeRelay      func(context.Context, RuntimeRelay)
	Runtime           *executioncontrol.RuntimeService
	Authority         *AuthorityProvider
	Instance          string
	ClientCAs         *x509.CertPool
	TrustDomain       string
	CertificateActive CertificateActive
	CurrentClientCAs  func(context.Context) (*x509.CertPool, error)
	ExecutionControl  *executioncontrol.Service
	// ServingNames is the operator allowlist for component listener certificates
	// (platform.internal.names). Component dial names must be listed here before
	// the API will sign them.
	ServingNames []string
}

type Handler struct {
	runtimeRelay func(context.Context, RuntimeRelay)
	outputStore  store.ExecutionOutputStore
	outputBlobs  executionBlobs
	runtimeDelta func(context.Context, string, sse.RuntimeDelta)
	runtime      *executioncontrol.RuntimeService
	authority    *AuthorityProvider
	instance     string
	ledger       store.ExecutionClaimAPIStore
	ca           *x509.CertPool
	domain       string
	active       CertificateActive
	currentCAs   func(context.Context) (*x509.CertPool, error)
	control      *executioncontrol.Service
	serving      map[string]bool
	mu           sync.Mutex
	wake         map[string]chan struct{}
}

// New fails closed until internal CA trust and authoritative enrollment checks
// are supplied. Production installs this handler on a separate mTLS listener.
func New(ledger store.ExecutionClaimAPIStore, cfg Config) (*Handler, error) {
	if ledger == nil || cfg.ClientCAs == nil || !token(cfg.TrustDomain) || cfg.CertificateActive == nil {
		return nil, errors.New("incomplete internal control API configuration")
	}
	if cfg.Authority != nil && cfg.CurrentClientCAs == nil {
		cfg.CurrentClientCAs = cfg.Authority.CurrentClientCAs
	}
	return &Handler{ledger: ledger, runtimeRelay: cfg.RuntimeRelay, runtime: cfg.Runtime, authority: cfg.Authority, instance: cfg.Instance, ca: cfg.ClientCAs.Clone(), domain: cfg.TrustDomain, active: cfg.CertificateActive, currentCAs: cfg.CurrentClientCAs, control: cfg.ExecutionControl,
		serving: servingSet(cfg.ServingNames),
		wake:    map[string]chan struct{}{"cluster_tool": make(chan struct{}), "sandbox": make(chan struct{}), "host": make(chan struct{}), "runtime": make(chan struct{})}}, nil
}

func servingSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if token(name) {
			set[name] = true
		}
	}
	return set
}

// Notify is a delivery hook for committed outbox notifications. It grants no
// authority. The poll deadline also rechecks changes from other API replicas,
// dropped notifications and expired leases without keeping a transaction open.
func (h *Handler) Notify(executorType string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ch, ok := h.wake[executorType]; ok {
		close(ch)
		h.wake[executorType] = make(chan struct{})
	}
}

func (h *Handler) subscribe(executorType string) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wake[executorType]
}

type claimInput struct {
	WorkerID     string                      `json:"workerId"`
	ExecutorType string                      `json:"executorType"`
	Capabilities []store.ExecutionCapability `json:"capabilities"`
	LeaseSeconds int                         `json:"leaseSeconds"`
	WaitSeconds  *int                        `json:"waitSeconds,omitempty"`
}

type leaseInput struct {
	ClaimGeneration int64 `json:"claimGeneration"`
	LeaseSeconds    int   `json:"leaseSeconds"`
}

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func reply(w http.ResponseWriter, r *http.Request, status int, data any, failure *apiError) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID"))
	if status == 204 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		RequestID string    `json:"requestId"`
		Data      any       `json:"data,omitempty"`
		Error     *apiError `json:"error,omitempty"`
	}{r.Header.Get("X-Request-ID"), data, failure})
}

func fail(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	reply(w, r, status, nil, &apiError{code, message, status == 503})
}

func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	id, err := h.identity(r)
	if err != nil {
		if errors.Is(err, errUnauthenticated) {
			fail(w, r, 401, "UNAUTHENTICATED", "服务身份无效或已撤销")
		} else if errors.Is(err, errWrongAudience) {
			fail(w, r, 403, "PERMISSION_DENIED", "该组件身份不允许访问此服务")
		} else {
			fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "暂时无法复核服务身份")
		}
		return Identity{}, false
	}
	return id, true
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/internal/v1/workloads/") && strings.HasSuffix(r.URL.Path, "/certificates") {
		h.enroll(w, r)
		return
	}
	id, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if id.Role == "api" && r.Method == http.MethodPost && r.URL.Path == "/internal/v1/runtime-stream/relay" {
		h.receiveRuntimeRelay(w, r)
		return
	}
	gatewayConsume := id.Role == "gateway" && strings.HasPrefix(r.URL.Path, "/internal/v1/start-permits/") && strings.HasSuffix(r.URL.Path, "/consume")
	gatewayAuthorize := id.Role == "gateway" && strings.HasPrefix(r.URL.Path, "/internal/v1/access-leases/") && strings.HasSuffix(r.URL.Path, "/authorize")
	gatewayDispatch := id.Role == "gateway" && strings.HasPrefix(r.URL.Path, "/internal/v1/access-leases/") && strings.HasSuffix(r.URL.Path, "/dispatch")
	gatewayReveal := id.Role == "gateway" && strings.HasPrefix(r.URL.Path, "/internal/v1/gateway/reveals/")
	gatewayObservation := id.Role == "gateway" && r.URL.Path == "/internal/v1/gateway/requests"
	apiNotification := id.Role == "api" && r.URL.Path == "/internal/v1/notifications"
	certificateRenewal := validServiceRole(id.Role) && strings.HasPrefix(r.URL.Path, "/internal/v1/workloads/") && strings.HasSuffix(r.URL.Path, "/certificates/renew")
	runtimeRequest := id.Role == "runtime" && strings.HasPrefix(r.URL.Path, "/internal/v1/runs/")
	peerServing := validServiceRole(id.Role) && strings.HasPrefix(r.URL.Path, "/internal/v1/workloads/") && strings.HasSuffix(r.URL.Path, "/serving-certificates")
	if runtimeRequest {
		h.runtimeRequest(w, r, id)
		return
	}
	if executorFor(id.Role) == "" && !gatewayConsume && !gatewayAuthorize && !gatewayDispatch && !gatewayObservation && !gatewayReveal && !apiNotification && !certificateRenewal && !peerServing {
		fail(w, r, 403, "PERMISSION_DENIED", "该组件角色不能领取或续租执行")
		return
	}
	if r.Method == http.MethodGet && executorFor(id.Role) != "" && strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") {
		h.executionView(w, r, id)
		return
	}
	if r.Method == http.MethodPost && executorFor(id.Role) != "" && strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") && strings.HasSuffix(r.URL.Path, "/output") {
		pathID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/"), "/output")
		if !token(pathID) || !token(r.Header.Get("X-Request-ID")) || r.URL.EscapedPath() != r.URL.Path {
			fail(w, r, 400, "INVALID_ARGUMENT", "结果上传标识无效")
			return
		}
		h.uploadExecutionOutput(w, r, id, pathID)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(w, r, 405, "METHOD_NOT_ALLOWED", "该接口仅接受 POST")
		return
	}
	if !token(r.Header.Get("X-Request-ID")) || !token(r.Header.Get("Idempotency-Key")) || r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path {
		fail(w, r, 400, "INVALID_ARGUMENT", "请求标识、幂等键或路径无效")
		return
	}
	if r.Header.Get("Content-Type") != "application/json" {
		fail(w, r, 415, "INVALID_ARGUMENT", "请求必须使用 application/json")
		return
	}
	switch {
	case gatewayReveal:
		h.authorizeSecretReveal(w, r, id)
	case r.URL.Path == "/internal/v1/gateway/requests":
		if !gatewayObservation {
			fail(w, r, 403, "PERMISSION_DENIED", "仅 Gateway 可提交受信观察")
			return
		}
		h.recordPodObservation(w, r, id)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") && strings.HasSuffix(r.URL.Path, "/reconciliation"):
		idPath := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/"), "/reconciliation")
		if !token(idPath) {
			fail(w, r, 400, "INVALID_ARGUMENT", "执行标识无效")
			return
		}
		h.reconcile(w, r, id, idPath)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/access-leases/") && strings.HasSuffix(r.URL.Path, "/dispatch"):
		if !gatewayDispatch {
			fail(w, r, 403, "PERMISSION_DENIED", "仅 Gateway 可登记目标派发")
			return
		}
		leaseID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/access-leases/"), "/dispatch")
		if !token(leaseID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "访问租约标识无效")
			return
		}
		h.admitTargetDispatch(w, r, id, leaseID)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") && strings.HasSuffix(r.URL.Path, "/results"):
		executionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/"), "/results")
		if !token(executionID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "执行标识无效")
			return
		}
		h.recordResult(w, r, id, executionID)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/access-leases/") && strings.HasSuffix(r.URL.Path, "/authorize"):
		if !gatewayAuthorize {
			fail(w, r, 403, "PERMISSION_DENIED", "仅 Gateway 可复核目标访问")
			return
		}
		leaseID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/access-leases/"), "/authorize")
		if !token(leaseID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "访问租约标识无效")
			return
		}
		h.authorizeTarget(w, r, leaseID)
	case certificateRenewal:
		h.renewCertificate(w, r, id)
	case peerServing:
		h.peerServingCertificate(w, r, id)
	case r.URL.Path == "/internal/v1/notifications":
		if !apiNotification {
			fail(w, r, 403, "PERMISSION_DENIED", "该角色不能发送内部通知")
			return
		}
		h.notification(w, r)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/start-permits/") && strings.HasSuffix(r.URL.Path, "/consume"):
		permitID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/start-permits/"), "/consume")
		if !token(permitID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "许可标识无效")
			return
		}
		h.consumePermit(w, r, id, permitID)
	case r.URL.Path == "/internal/v1/executions/claims":
		h.claim(w, r, id)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") && strings.HasSuffix(r.URL.Path, "/start-permits"):
		executionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/"), "/start-permits")
		if !token(executionID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "执行标识无效")
			return
		}
		h.issuePermit(w, r, id, executionID)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") && strings.HasSuffix(r.URL.Path, "/started"):
		executionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/"), "/started")
		if !token(executionID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "执行标识无效")
			return
		}
		h.recordStarted(w, r, id, executionID)
	case strings.HasPrefix(r.URL.Path, "/internal/v1/executions/") && strings.HasSuffix(r.URL.Path, "/lease"):
		executionID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/v1/executions/"), "/lease")
		if !token(executionID) {
			fail(w, r, 400, "INVALID_ARGUMENT", "执行标识无效")
			return
		}
		h.renew(w, r, id, executionID)
	default:
		fail(w, r, 404, "NOT_FOUND", "内部接口不存在")
	}
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeLimit(w, r, dst, 32<<10)
}

func decodeLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	err := d.Decode(dst)
	if err == nil {
		err = d.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		fail(w, r, 413, "PAYLOAD_TOO_LARGE", "请求内容过大")
	} else {
		fail(w, r, 400, "INVALID_ARGUMENT", "请求字段或 JSON 格式无效")
	}
	return false
}

func requestKey(r *http.Request, id Identity, input any) store.ExecutionRequestKey {
	encoded, _ := json.Marshal(input)
	fingerprint := sha256.Sum256(encoded)
	// The existing MySQL text keys use case-insensitive collation. Hash both
	// opaque identities and keys so distinct case-sensitive inputs stay distinct.
	key := sha256.Sum256([]byte(r.Header.Get("Idempotency-Key")))
	return store.ExecutionRequestKey{Principal: holderID(id), Method: r.Method, Path: r.URL.Path, Key: hex.EncodeToString(key[:]), Fingerprint: hex.EncodeToString(fingerprint[:])}
}

// Bind the holder to the full service principal, including role, instead of an
// instance name which can collide across roles or MySQL text collation.
func holderID(id Identity) string {
	principal := sha256.Sum256([]byte(id.Principal))
	return "controlapi:" + hex.EncodeToString(principal[:])
}

func storeFailure(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrGatewayDispatchConflict):
		fail(w, r, 409, "DISPATCH_CONFLICT", "派发已登记或绑定失效，请核对原执行结果")
	case errors.Is(err, store.ErrIdempotencyConflict):
		fail(w, r, 409, "IDEMPOTENCY_CONFLICT", "同一幂等键的请求内容已改变")
	case errors.Is(err, store.ErrExecutionClaimConflict), errors.Is(err, store.ErrExecutionPermitConflict), errors.Is(err, store.ErrTargetLeaseConflict), errors.Is(err, store.ErrExecutionResultConflict):
		fail(w, r, 409, "EXECUTION_STATE_CONFLICT", "执行状态或领取代次已改变")
	case errors.Is(err, store.ErrNotFound):
		fail(w, r, 404, "NOT_FOUND", "执行记录不存在")
	default:
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "执行账暂时不可用，请保留原幂等键重试")
	}
}

func (h *Handler) claim(w http.ResponseWriter, r *http.Request, id Identity) {
	var input claimInput
	if !decode(w, r, &input) {
		return
	}
	if input.WorkerID == "" || input.ExecutorType == "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "必须指定 Worker 与执行类型")
		return
	}
	if input.WorkerID != id.Instance || input.ExecutorType != executorFor(id.Role) {
		fail(w, r, 403, "PERMISSION_DENIED", "Worker 或执行类型与服务身份不匹配")
		return
	}
	if input.LeaseSeconds == 0 {
		input.LeaseSeconds = 30
	}
	if input.WaitSeconds == nil {
		seconds := 20
		input.WaitSeconds = &seconds
	}
	if input.LeaseSeconds < 10 || input.LeaseSeconds > 120 || *input.WaitSeconds < 0 || *input.WaitSeconds > 20 || len(input.Capabilities) == 0 || len(input.Capabilities) > 64 {
		fail(w, r, 400, "INVALID_ARGUMENT", "租期、等待时间或能力列表无效")
		return
	}
	for _, capability := range input.Capabilities {
		if !token(capability.ToolName) || !token(capability.ToolVersion) {
			fail(w, r, 400, "INVALID_ARGUMENT", "能力必须指定工具名和版本")
			return
		}
	}
	sort.Slice(input.Capabilities, func(i, j int) bool {
		a, b := input.Capabilities[i], input.Capabilities[j]
		if a.ToolName != b.ToolName {
			return a.ToolName < b.ToolName
		}
		return a.ToolVersion < b.ToolVersion
	})
	for i := 1; i < len(input.Capabilities); i++ {
		if input.Capabilities[i] == input.Capabilities[i-1] {
			fail(w, r, 400, "INVALID_ARGUMENT", "能力列表不能重复")
			return
		}
	}
	key := requestKey(r, id, input)
	deadline := time.Now().Add(time.Duration(*input.WaitSeconds) * time.Second)
	for r.Context().Err() == nil {
		// Subscribe before querying to avoid losing a commit notification in
		// the interval between an empty query and entering the wait.
		wake := h.subscribe(input.ExecutorType)
		if _, ok := h.authenticate(w, r); !ok {
			return
		}
		callCtx, release := context.WithTimeout(r.Context(), 5*time.Second)
		receipt, err := h.ledger.ClaimExecutionRequest(callCtx, key, input.ExecutorType, holderID(id),
			time.Duration(input.LeaseSeconds)*time.Second, input.Capabilities, !time.Now().Before(deadline))
		release()
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			storeFailure(w, r, err)
			return
		}
		if receipt != nil {
			if receipt.StatusCode == 204 {
				reply(w, r, 204, nil, nil)
				return
			}
			data, err := claimData(receipt.Claim)
			if err != nil {
				storeFailure(w, r, err)
				return
			}
			reply(w, r, 200, data, nil)
			return
		}
		if !h.waitForChange(w, r, wake, deadline) {
			return
		}
	}
}

func (h *Handler) waitForChange(w http.ResponseWriter, r *http.Request, wake <-chan struct{}, deadline time.Time) bool {
	timer := time.NewTimer(max(0, time.Until(deadline)))
	defer timer.Stop()
	identityCheck := time.NewTicker(time.Second)
	defer identityCheck.Stop()
	for {
		select {
		case <-r.Context().Done():
			return false
		case <-wake:
			return true
		case <-timer.C:
			return true
		case <-identityCheck.C:
			// Revoke a waiting service promptly, without a per-second claim
			// transaction or treating identity liveness as execution authority.
			if _, ok := h.authenticate(w, r); !ok {
				return false
			}
		}
	}
}

func (h *Handler) renew(w http.ResponseWriter, r *http.Request, id Identity, executionID string) {
	var input leaseInput
	if !decode(w, r, &input) {
		return
	}
	if input.LeaseSeconds == 0 {
		input.LeaseSeconds = 30
	}
	if input.ClaimGeneration <= 0 || input.LeaseSeconds < 10 || input.LeaseSeconds > 120 {
		fail(w, r, 400, "INVALID_ARGUMENT", "领取代次或租期无效")
		return
	}
	callCtx, release := context.WithTimeout(r.Context(), 5*time.Second)
	defer release()
	receipt, err := h.ledger.RenewExecutionRequest(callCtx, requestKey(r, id, input),
		store.ExecutionFence{ExecutionID: executionID, WorkerID: holderID(id), Generation: input.ClaimGeneration}, executorFor(id.Role), time.Duration(input.LeaseSeconds)*time.Second)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	reply(w, r, 200, struct {
		LeaseUntil      time.Time `json:"leaseUntil"`
		CancelRequested bool      `json:"cancelRequested"`
	}{receipt.LeaseUntil, receipt.CancelRequested}, nil)
}

// A dedicated wire DTO keeps JSON objects as objects rather than exporting
// store's JSON strings or database-specific nullable fields.
func claimData(claim *store.CanonicalExecutionClaim) (any, error) {
	if claim == nil {
		return nil, errors.New("missing execution receipt")
	}
	s := claim.ExecutionSpec
	spec := map[string]any{
		"executionId": s.ExecutionID, "sessionId": s.SessionID, "taskId": s.TaskID, "runId": s.RunID, "toolCallId": s.ToolCallID,
		"approvalId": s.ApprovalID, "actorId": s.ActorID, "executorType": s.ExecutorType, "toolName": s.ToolName, "toolVersion": s.ToolVersion,
		"credentialVersion": s.CredentialVersion, "specDigest": s.SpecDigest,
		"originType": s.OriginType, "originId": s.OriginID, "goalId": s.GoalID, "goalVersion": s.GoalVersion, "stepId": s.StepID, "approvalKind": s.ApprovalKind,
	}
	for field, value := range map[string]string{"arguments": s.Arguments, "target": s.Target, "identityRef": s.IdentityRef, "outputPolicy": s.OutputPolicy, "contentRefs": s.ContentRefs} {
		if !json.Valid([]byte(value)) {
			return nil, errors.New("invalid execution JSON")
		}
		spec[field] = json.RawMessage(value)
	}
	return map[string]any{"executionSpec": spec, "claimGeneration": claim.Fence.Generation, "leaseUntil": claim.LeaseUntil,
		"revision": claim.Revision, "recovery": claim.Recovery, "dispatchId": claim.DispatchID}, nil
}
