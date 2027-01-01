package executionworker

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDispatchDiagnosticPreservesUnknownOutcome(t *testing.T) {
	result := makeResult("dispatch", Outcome{FailureStage: "run"}, errors.New("private credential detail"))
	var summary struct {
		FailureStage string
		Confirmed    bool
	}
	if err := json.Unmarshal([]byte(result.Summary), &summary); err != nil {
		t.Fatal(err)
	}
	if result.Status != "needs_review" || summary.Confirmed || summary.FailureStage != "run" {
		t.Fatalf("incorrect unknown disposition: %+v", result)
	}
	if strings.Contains(result.Summary, "private credential detail") {
		t.Fatal("raw error leaked into result")
	}
}
