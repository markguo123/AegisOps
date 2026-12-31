package agentruntime

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type partRedactor interface {
	Push(string) (string, error)
	Flush() string
}
type safeRuntimeMessage struct {
	message                store.RuntimeChatMessage
	redactors              map[string]partRedactor
	sent                   map[string]int
	firstContent           bool
	firstParts             map[string]bool
	lastWrite, lastPreview time.Time
}
type runtimeMessageFlow struct {
	engine    *GeneralEngine
	run       controlclient.RunClaim
	write     func(context.Context, store.RuntimeChatText) error
	messages  map[string]*safeRuntimeMessage
	publisher interface {
		PublishDelta(context.Context, string, int64, uint64, sse.MessageDeltaData) error
	}
}

func newRuntimeMessageFlow(e *GeneralEngine, run controlclient.RunClaim, write func(context.Context, store.RuntimeChatText) error) *runtimeMessageFlow {
	f := &runtimeMessageFlow{engine: e, run: run, write: write, messages: map[string]*safeRuntimeMessage{}}
	f.publisher, _ = e.Checkpoints.(interface {
		PublishDelta(context.Context, string, int64, uint64, sse.MessageDeltaData) error
	})
	return f
}

func (f *runtimeMessageFlow) commit(ctx context.Context, m *safeRuntimeMessage) error {
	started := time.Now()
	for i := range m.message.Parts {
		p := &m.message.Parts[i]
		if len(p.Text) > m.sent[p.PartID] {
			p.LastIndex++
		}
	}
	copy := m.message
	copy.Parts = append([]sse.Part(nil), copy.Parts...)
	text := store.RuntimeChatText{Message: &copy}
	// Keep the in-process compatibility view useful to existing checkpointers.
	for _, p := range copy.Parts {
		if p.Type == sse.PartText {
			text.Text, text.PartID, text.LastIndex = p.Text, p.PartID, p.LastIndex
		}
	}
	text.MessageID, text.Complete = copy.MessageID, copy.Status == sse.MessageCompleted && copy.Purpose == sse.PurposeFinal
	if err := f.write(ctx, text); err != nil {
		return err
	}
	slog.Info("Runtime chat checkpoint committed", "run_id", f.run.RunID, "generation", f.run.ClaimGeneration, "message_id", copy.MessageID, "status", copy.Status, "safe_bytes", runtimeMessageBytes(copy), "elapsed_ms", time.Since(started).Milliseconds())
	for _, p := range copy.Parts {
		m.sent[p.PartID] = len(p.Text)
	}
	m.lastWrite, m.lastPreview = time.Now(), time.Now()
	return nil
}

func (f *runtimeMessageFlow) emit(ctx context.Context, event sse.Event) error {
	switch data := event.Data.(type) {
	case sse.MessageStartedData:
		if data.Message == nil {
			return errors.New("missing model message")
		}
		source := data.Message
		m := f.messages[source.MessageID]
		if m == nil {
			m = &safeRuntimeMessage{message: store.RuntimeChatMessage{Version: 1, MessageID: source.MessageID, Purpose: sse.PurposePending, Status: sse.MessageStreaming}, redactors: map[string]partRedactor{}, sent: map[string]int{}}
			f.messages[source.MessageID] = m
			m.firstParts = map[string]bool{}
			slog.Info("Runtime model message started", "run_id", f.run.RunID, "generation", f.run.ClaimGeneration, "message_id", source.MessageID)
		}
		for _, p := range source.Parts {
			if p.Type != sse.PartText && p.Type != sse.PartReasoning {
				return errors.New("invalid model part")
			}
			if m.redactors[p.PartID] == nil {
				m.message.Parts = append(m.message.Parts, sse.Part{PartID: p.PartID, Type: p.Type})
				m.redactors[p.PartID] = service.NewStreamRedactor()
			}
		}
		return f.commit(ctx, m)
	case sse.MessageDeltaData:
		m := f.messages[data.MessageID]
		if m == nil || m.redactors[data.PartID] == nil || m.message.Status != sse.MessageStreaming {
			return errors.New("model delta has no live part")
		}
		safe, err := m.redactors[data.PartID].Push(data.Delta)
		if err != nil {
			return err
		}
		if safe == "" {
			return nil
		}
		for i := range m.message.Parts {
			p := &m.message.Parts[i]
			if p.PartID != data.PartID {
				continue
			}
			if !m.firstParts[p.PartID] {
				m.firstParts[p.PartID] = true
				slog.Info("Runtime first safe model part", "run_id", f.run.RunID, "generation", f.run.ClaimGeneration, "message_id", m.message.MessageID, "part_type", p.Type)
			}
			p.Text += safe
			if runtimeMessageBytes(m.message) > 256<<10 {
				return errors.New("runtime message exceeds checkpoint limit")
			}
			if !m.firstContent || time.Since(m.lastWrite) >= 750*time.Millisecond {
				m.firstContent = true
				return f.commit(ctx, m)
			}
			if f.publisher != nil && time.Since(m.lastPreview) >= 100*time.Millisecond && len(p.Text)-m.sent[p.PartID] <= 4096 {
				f.engine.previewSeq++
				previewCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				err := f.publisher.PublishDelta(previewCtx, f.run.RunID, f.run.ClaimGeneration, f.engine.previewSeq, sse.MessageDeltaData{MessageID: m.message.MessageID, PartID: p.PartID, Index: p.LastIndex, Delta: p.Text[m.sent[p.PartID]:]})
				cancel()
				if err != nil {
					f.publisher = nil
				} else {
					m.sent[p.PartID] = len(p.Text)
					p.LastIndex++
				}
				m.lastPreview = time.Now()
			}
		}
	case sse.MessageCompletedData:
		return f.complete(ctx, data.Message)
	case sse.MessageFailedData:
		return f.complete(ctx, data.Message)
	}
	return nil
}

func (f *runtimeMessageFlow) complete(ctx context.Context, source *sse.Message) error {
	if source == nil {
		return errors.New("missing completed model message")
	}
	m := f.messages[source.MessageID]
	if m == nil {
		return errors.New("completed model message has no shell")
	}
	for i := range m.message.Parts {
		p := &m.message.Parts[i]
		// Terminal snapshots may contain a non-streamed or exact-value-redacted
		// answer. Reuse the complete-text stream redactor, never raw source text.
		for _, original := range source.Parts {
			if original.PartID != p.PartID {
				continue
			}
			r := service.NewStreamRedactor()
			safe, err := r.Push(original.Text)
			if err != nil {
				return err
			}
			p.Text = safe + r.Flush()
			p.LastIndex++
		}
	}
	if runtimeMessageBytes(m.message) > 256<<10 {
		return errors.New("runtime message exceeds checkpoint limit")
	}
	m.message.Status, m.message.Purpose = source.Status, source.Purpose
	if source.Status != sse.MessageCompleted {
		m.message.Purpose = sse.PurposePending
	}
	if err := f.commit(ctx, m); err != nil {
		return err
	}
	if m.message.Purpose == sse.PurposeFinal {
		f.engine.finalMessage = true
	}
	return nil
}

func runtimeMessageBytes(m store.RuntimeChatMessage) int {
	n := 0
	for _, p := range m.Parts {
		n += len(p.Text)
	}
	return n
}
