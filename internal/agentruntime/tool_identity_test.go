package agentruntime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/tools"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

func TestToolCallIdentityUsesLoopCallID(t *testing.T) {
	ctx := tools.WithToolCallID(context.Background(), "call_abc123")
	first, err := toolCallIdentity(ctx, "pod", 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := toolCallIdentity(ctx, "pod", 0)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("same call and sub-index must be stable: %q != %q", first, second)
	}
	if !strings.HasPrefix(first, "call_x5fabc123.pod.0") {
		t.Fatalf("identity %q must be derived from the loop tool call id", first)
	}
	if !workloadidentity.Identifier(first) {
		t.Fatalf("identity %q is not a valid workload identifier", first)
	}
}

func TestToolCallIdentityNewCallGetsNewObservation(t *testing.T) {
	first, err := toolCallIdentity(tools.WithToolCallID(context.Background(), "call-1"), "pod", 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := toolCallIdentity(tools.WithToolCallID(context.Background(), "call-2"), "pod", 0)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("a fresh same-param call must produce a new observation identity: %q", first)
	}
}

func TestToolCallIdentityDistinguishesSubOperations(t *testing.T) {
	ctx := tools.WithToolCallID(context.Background(), "call-1")
	if toolCallIdentity2(t, ctx, "pod", 0) == toolCallIdentity2(t, ctx, "pod-candidates", 0) {
		t.Fatal("sub operations of one call must carry a stable distinct sub-index")
	}
	if toolCallIdentity2(t, ctx, "pod", 0) == toolCallIdentity2(t, ctx, "pod", 1) {
		t.Fatal("different ordinals must produce distinct identities")
	}
}

func TestToolCallIdentitySanitizesAndBounds(t *testing.T) {
	raw := strings.Repeat("a", 200) + "/=:? "
	ctx := tools.WithToolCallID(context.Background(), raw)
	identity := toolCallIdentity2(t, ctx, "namespace-events", 3)
	if !workloadidentity.Identifier(identity) {
		t.Fatalf("identity %q is not a valid workload identifier", identity)
	}
	if len(identity) > 128 {
		t.Fatalf("identity length %d exceeds the 128 bound", len(identity))
	}
	other := toolCallIdentity2(t, tools.WithToolCallID(context.Background(), raw+"x"), "namespace-events", 3)
	if identity == other {
		t.Fatal("truncated identities must keep the digest distinction")
	}
}

func TestToolCallIdentityRejectsMissingLoopID(t *testing.T) {
	if _, err := toolCallIdentity(context.Background(), "pod", 0); !errors.Is(err, errMissingToolCallID) {
		t.Fatalf("missing loop id must be rejected, got %v", err)
	}
}

func TestBeginToolCallDetectsParameterConflict(t *testing.T) {
	engine := &GeneralEngine{}
	ctx := tools.WithToolCallID(context.Background(), "call-1")
	if _, err := engine.beginToolCall(ctx, "pod", 0, "default/web"); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.beginToolCall(ctx, "pod", 0, "default/web"); err != nil {
		t.Fatalf("identical retry must be allowed: %v", err)
	}
	if _, err := engine.beginToolCall(ctx, "pod", 0, "default/api"); !errors.Is(err, errToolCallConflict) {
		t.Fatalf("changed parameters must conflict, got %v", err)
	}
}

func toolCallIdentity2(t *testing.T, ctx context.Context, branch string, ordinal int) string {
	t.Helper()
	identity, err := toolCallIdentity(ctx, branch, ordinal)
	if err != nil {
		t.Fatal(err)
	}
	return identity
}