package controlapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/k8s-ai/k8s-ai/internal/objectstore"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// SetExecutionOutputStorage is called before starting the internal listener.
func (h *Handler) SetExecutionOutputStorage(storage store.ExecutionOutputStore, blobs executionBlobs) {
	h.outputStore, h.outputBlobs = storage, blobs
}

const maxExecutionOutput = 1 << 20

type executionBlobs interface {
	Put(context.Context, objectstore.Spec, io.Reader) (objectstore.Ref, error)
	Get(context.Context, string) (io.ReadCloser, objectstore.Ref, error)
	Driver() string
}

func (h *Handler) uploadExecutionOutput(w http.ResponseWriter, r *http.Request, identity Identity, id string) {
	if h.control == nil || h.outputStore == nil || h.outputBlobs == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "结果对象存储未就绪")
		return
	}
	generation, err := strconv.ParseInt(r.Header.Get("X-Claim-Generation"), 10, 64)
	if err != nil || generation <= 0 || r.Header.Get("Content-Type") != "text/plain" || r.URL.RawQuery != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "结果上传参数无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	claim, err := h.control.Store.GetCanonicalExecution(ctx, id)
	if err != nil {
		storeFailure(w, r, err)
		return
	}
	if claim.Fence.WorkerID != holderID(identity) || claim.Fence.Generation != generation ||
		claim.ExecutorType != executorFor(identity.Role) || claim.PreviousStatus != "running" || !claim.LeaseUntil.After(time.Now()) {
		storeFailure(w, r, store.ErrExecutionClaimConflict)
		return
	}
	var policy struct {
		MaxBytes *int64 `json:"maxBytes"`
	}
	if json.Unmarshal([]byte(claim.OutputPolicy), &policy) != nil || policy.MaxBytes != nil && *policy.MaxBytes <= 0 {
		fail(w, r, http.StatusForbidden, "PERMISSION_DENIED", "执行策略禁止保存结果对象")
		return
	}
	limit := int64(maxExecutionOutput)
	if policy.MaxBytes != nil {
		limit = min(limit, *policy.MaxBytes)
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		fail(w, r, 413, "PAYLOAD_TOO_LARGE", "结果超过上传限制")
		return
	}
	if len(raw) == 0 || !utf8.Valid(raw) {
		fail(w, r, 400, "INVALID_ARGUMENT", "结果必须是 UTF-8 文本")
		return
	}
	text := store.RedactJSONPayload(string(raw))
	if int64(len(text)) > limit {
		fail(w, r, 413, "PAYLOAD_TOO_LARGE", "结果超过上传限制")
		return
	}
	hash := sha256.Sum256([]byte(id + "\x00" + text))
	outputID := "output-" + hex.EncodeToString(hash[:])
	scope := sha256.Sum256([]byte(id))
	ref, err := h.outputBlobs.Put(ctx, objectstore.Spec{Category: objectstore.CategoryExports, Scope: []string{hex.EncodeToString(scope[:])},
		Ext: ".txt", MediaType: "text/plain", CreatedBy: claim.ActorID}, strings.NewReader(text))
	if err != nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "结果对象写入失败")
		return
	}
	if err := h.outputStore.PinExecutionOutput(ctx, claim.Fence, outputID, ref, h.outputBlobs.Driver()); err != nil {
		storeFailure(w, r, err)
		return
	}
	reply(w, r, 201, map[string]any{"outputRef": outputID, "size": ref.Size}, nil)
}

func (h *Handler) readExecutionOutput(w http.ResponseWriter, r *http.Request, ctx context.Context, id string, view *store.ExecutionView) {
	if h.outputStore == nil || h.outputBlobs == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "结果对象存储未就绪")
		return
	}
	if view.Result == nil || view.Result.OutputRef == "" {
		fail(w, r, 404, "NOT_FOUND", "此执行没有可读结果引用")
		return
	}
	a, err := h.outputStore.GetArtifact(ctx, view.Result.OutputRef)
	if err != nil || a.ExecutionID != id || a.Status != "complete" || !a.RetentionUntil.After(time.Now()) {
		fail(w, r, 404, "NOT_FOUND", "此执行没有可读结果引用")
		return
	}
	body, ref, err := h.outputBlobs.Get(ctx, a.ObjectRef)
	if err != nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "结果对象不可读取")
		return
	}
	defer body.Close()
	if ref.SHA256 != a.SHA256 || ref.Size != a.Size || a.Size > maxExecutionOutput {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "结果对象校验失败")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(body, a.Size+1))
	actual := sha256.Sum256(raw)
	if err != nil || int64(len(raw)) != a.Size || hex.EncodeToString(actual[:]) != a.SHA256 {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "结果对象校验失败")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(a.Size, 10))
	_, _ = w.Write(raw)
}
