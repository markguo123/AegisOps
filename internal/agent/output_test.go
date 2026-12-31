package agent

import (
	"context"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"testing"
)

type outputTestFlow struct{}

func (outputTestFlow) Emit(context.Context, sse.Event) {}
func TestFlowOnlyLeavesLegacyBusUnused(t *testing.T) {
	a := New(Options{FlowOnly: true, Flow: outputTestFlow{}})
	for i := 0; i < 200; i++ {
		a.Emit(Message{})
		a.EmitCritical(Message{})
	}
	if len(a.Output) != 0 {
		t.Fatal("legacy output received Flow-only messages")
	}
}
func TestLegacyOutputRemainsEnabled(t *testing.T) {
	for _, opts := range []Options{{}, {FlowOnly: true}} {
		a := New(opts)
		a.EmitCritical(Message{})
		if len(a.Output) != 1 {
			t.Fatal("legacy delivery disabled without Flow")
		}
	}
}
