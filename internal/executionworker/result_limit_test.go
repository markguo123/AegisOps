package executionworker

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestScanStructuredResultByteLimit(t *testing.T) {
	base, _ := json.Marshal(tools.ToolResult{Text: ""})
	for _, size := range []int{(256 << 10) - 1, 256 << 10, (256 << 10) + 1} {
		result := tools.ToolResult{Text: strings.Repeat("x", size-len(base))}
		// Text has omitempty, so account for the newly introduced JSON field.
		raw, _ := json.Marshal(result)
		result.Text = result.Text[:len(result.Text)-(len(raw)-size)]
		safe, err := safeScanResult(result)
		if err != nil {
			t.Fatal(err)
		}
		if (safe.ErrorCode == "OUTPUT_LIMIT") != (size > 256<<10) {
			t.Fatalf("scan size %d: %s", size, safe.ErrorCode)
		}
	}
	result := tools.ToolResult{Text: strings.Repeat("测试<&>", 30000)}
	safe, err := safeScanResult(result)
	if err != nil || safe.ErrorCode != "OUTPUT_LIMIT" {
		t.Fatal("escaped JSON bytes bypassed structured result limit")
	}
}

func TestResultEnvelopeLimitPreservesUnknown(t *testing.T) {
	w := &Worker{}
	fence := store.ExecutionFence{Generation: 1, ExecutionID: "execution"}
	for _, status := range []string{"needs_review", "succeeded"} {
		summary, _ := json.Marshal(map[string]string{"text": strings.Repeat("<", 100000)})
		input := store.ExecutionResult{ResultID: "dispatch-result", Status: status, Summary: string(summary), EvidenceRefs: "[]"}
		wire, err := resultEnvelope(fence, input)
		if err != nil || !errors.Is(controlclient.ValidateResultSize(wire), controlclient.ErrResultOutputLimit) {
			t.Fatal("expected oversized escaped envelope")
		}
		result := w.boundResult(t.Context(), fence, input)
		wire, err = resultEnvelope(fence, result)
		if err != nil || controlclient.ValidateResultSize(wire) != nil || !strings.Contains(result.Summary, "OUTPUT_LIMIT") {
			t.Fatal("missing bounded receipt")
		}
		if status == "needs_review" && result.Status != "needs_review" {
			t.Fatal("unknown operation was reclassified")
		}
		if result.ResultID != input.ResultID {
			t.Fatal("result identity changed")
		}
	}
	for _, err := range []error{controlclient.ErrResultOutputLimit, &controlclient.APIError{Status: http.StatusRequestEntityTooLarge}} {
		if retryableResult(err) {
			t.Fatal("deterministic output failure retried")
		}
	}
	if !retryableResult(errors.New("transport interrupted")) {
		t.Fatal("uncertain receipt cannot replay")
	}
}
