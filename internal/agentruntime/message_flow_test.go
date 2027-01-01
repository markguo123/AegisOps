package agentruntime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type previewCheckpointer struct {
	skillTestCheckpointer
	seq    []uint64
	deltas []sse.MessageDeltaData
}

func (c *previewCheckpointer) PublishDelta(_ context.Context, _ string, _ int64, seq uint64, d sse.MessageDeltaData) error {
	c.seq = append(c.seq, seq)
	c.deltas = append(c.deltas, d)
	return nil
}

func TestRuntimeMessagePartsRedactAndPreviewContinuously(t *testing.T) {
	cp := &previewCheckpointer{}
	e := &GeneralEngine{Checkpoints: cp}
	run := controlclient.RunClaim{RunID: "run", ClaimGeneration: 1}
	for _, id := range []string{"first", "continued"} {
		flow := newRuntimeMessageFlow(e, run, func(ctx context.Context, text store.RuntimeChatText) error {
			_, err := cp.WriteChatCheckpoint(ctx, "run", "key", 1, 0, json.RawMessage("{}"), text)
			return err
		})
		emit := func(data any) {
			t.Helper()
			if err := flow.emit(t.Context(), sse.Event{Data: data}); err != nil {
				t.Fatal(err)
			}
		}
		m := &sse.Message{MessageID: id, Status: sse.MessageStreaming, Purpose: sse.PurposePending, Parts: []sse.Part{{PartID: id + "-text", Type: sse.PartText}, {PartID: id + "-reason", Type: sse.PartReasoning}}}
		emit(sse.MessageStartedData{Message: m})
		push := func(part, text string) { emit(sse.MessageDeltaData{MessageID: id, PartID: id + part, Delta: text}) }
		push("-reason", "visible analysis. ")
		push("-reason", "pass")
		push("-reason", "word=never-visible")
		push("-reason", "\n")
		push("-text", "body. ")
		flow.messages[id].lastPreview = time.Now().Add(-time.Second)
		push("-reason", "more analysis. ")
		m.Status, m.Purpose = sse.MessageCompleted, sse.PurposeCommentary
		m.Parts[0].Text = "body. "
		m.Parts[1].Text = "visible analysis. password=never-visible\nmore analysis. "
		emit(sse.MessageCompletedData{Message: m})
	}
	if len(cp.seq) != 2 || cp.seq[0] != 1 || cp.seq[1] != 2 {
		t.Fatalf("sequence reset on continuation: %v", cp.seq)
	}
	for i, d := range cp.deltas {
		if d.Index != 1 || strings.Contains(d.Delta, "never-visible") {
			t.Fatalf("invalid preview %d: %+v", i, d)
		}
	}
	for _, text := range cp.progress {
		raw, _ := json.Marshal(text.Message)
		if strings.Contains(string(raw), "never-visible") {
			t.Fatal("cross-chunk secret escaped checkpoint")
		}
	}
}
