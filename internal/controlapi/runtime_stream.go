package controlapi

import (
	"context"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

var runtimeDeltaRedactor = security.NewRedactor()

type RuntimeRelay struct {
	RunID  string            `json:"runId"`
	Holder string            `json:"holder"`
	Input  runtimeDeltaInput `json:"input"`
}

type runtimeDeltaInput struct {
	Generation int64  `json:"claimGeneration"`
	Seq        uint64 `json:"seq"`
	Frame      struct {
		Type sse.EventType        `json:"event_type"`
		Data sse.MessageDeltaData `json:"data"`
	} `json:"frame"`
}

func (h *Handler) runtimeStream(w http.ResponseWriter, r *http.Request, identity Identity, runID string) {
	if r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "增量请求无效")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var input runtimeDeltaInput
	if !decode(w, r, &input) {
		return
	}
	h.deliverRuntimeDelta(w, r, RuntimeRelay{RunID: runID, Holder: holderID(identity), Input: input}, true)
}

func (h *Handler) receiveRuntimeRelay(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" {
		fail(w, r, 400, "INVALID_ARGUMENT", "增量转发请求无效")
		return
	}
	var relay RuntimeRelay
	if decode(w, r, &relay) {
		h.deliverRuntimeDelta(w, r, relay, false)
	}
}

func validRuntimeHolder(holder string) bool {
	digest, ok := strings.CutPrefix(holder, "controlapi:")
	if !ok || len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func (h *Handler) deliverRuntimeDelta(w http.ResponseWriter, r *http.Request, relay RuntimeRelay, forward bool) {
	if h.runtime == nil || h.runtime.Store == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "运行控制服务尚未就绪")
		return
	}
	input := relay.Input
	d := input.Frame.Data
	if !token(relay.RunID) || !validRuntimeHolder(relay.Holder) || input.Generation <= 0 || input.Seq == 0 || input.Seq > 1<<53-1 ||
		input.Frame.Type != sse.EventMessageDelta || !token(d.MessageID) || !token(d.PartID) ||
		d.Index < 0 || len(d.Delta) == 0 || len(d.Delta) > 4096 {
		fail(w, r, 400, "INVALID_ARGUMENT", "增量帧无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	run, err := h.runtime.Authorize(ctx, store.RunFence{RunID: relay.RunID, WorkerID: relay.Holder, Generation: input.Generation})
	if err != nil {
		runtimeFailure(w, r, err)
		return
	}
	h.mu.Lock()
	publish := h.runtimeDelta
	h.mu.Unlock()
	if publish == nil {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "增量转发未就绪")
		return
	}
	if run.TaskID == "" && run.SessionID != "" && run.TurnID != "" && run.Status == "running" {
		d.Delta = runtimeDeltaRedactor.Redact(d.Delta)
		publish(ctx, run.SessionID, sse.RuntimeDelta{
			RunID: relay.RunID, TurnID: run.TurnID, Generation: input.Generation, Seq: input.Seq, Delta: d,
		})
		if forward && h.runtimeRelay != nil {
			relay.Input.Frame.Data = d
			h.runtimeRelay(ctx, relay)
		}
	}
	reply(w, r, http.StatusAccepted, nil, nil)
}

// SetRuntimeDeltaPublisher installs the browser fanout after the API is assembled.
func (h *Handler) SetRuntimeDeltaPublisher(publish func(context.Context, string, sse.RuntimeDelta)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runtimeDelta = publish
}
