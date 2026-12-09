package agent

import (
	"encoding/json"
	"testing"
)

func TestCoerceToolArguments(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"replicas": map[string]any{"type": "integer"},
			"ratio":    map[string]any{"type": "number"},
			"force":    map[string]any{"type": "boolean"},
			"name":     map[string]any{"type": "string"},
			"nested": map[string]any{
				"type":       "object",
				"properties": map[string]any{"count": map[string]any{"type": "integer"}},
			},
			"items": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
		},
	}
	raw := json.RawMessage(`{"replicas":"3","ratio":"0.5","force":"TRUE","name":7,"nested":{"count":"2"},"items":["1","2"],"untouched":"x"}`)
	out := coerceToolArguments(schema, raw)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["replicas"] != float64(3) || got["ratio"] != 0.5 || got["force"] != true || got["name"] != "7" {
		t.Fatalf("scalar coercion: %+v", got)
	}
	if nested, _ := got["nested"].(map[string]any); nested["count"] != float64(2) {
		t.Fatalf("nested coercion: %+v", got["nested"])
	}
	items, _ := got["items"].([]any)
	if len(items) != 2 || items[0] != float64(1) || items[1] != float64(2) {
		t.Fatalf("array coercion: %+v", got["items"])
	}
	if got["untouched"] != "x" {
		t.Fatalf("undeclared field changed: %+v", got["untouched"])
	}
	// 解析失败保留原值，交给既有校验报 INVALID_ARGUMENT。
	bad := json.RawMessage(`{"replicas":"abc","force":"maybe"}`)
	var kept map[string]any
	if err := json.Unmarshal(coerceToolArguments(schema, bad), &kept); err != nil {
		t.Fatal(err)
	}
	if kept["replicas"] != "abc" || kept["force"] != "maybe" {
		t.Fatalf("lossy coercion must keep original: %+v", kept)
	}
	// 非法 JSON 原样返回。
	if string(coerceToolArguments(schema, json.RawMessage(`{`))) != `{` {
		t.Fatal("invalid JSON must pass through")
	}
}

func TestNormalizePlanStatusSynonyms(t *testing.T) {
	for raw, want := range map[string]string{
		"in_progress": "running",
		"in-progress": "running",
		"doing":       "running",
		"completed":   "done",
		"complete":    "done",
		"finished":    "done",
		"todo":        "pending",
		"queued":      "pending",
		"cancelled":   "skipped",
		"canceled":    "skipped",
		"error":       "failed",
		"failure":     "failed",
		" Running ":   "running",
		"blocked":     "blocked",
	} {
		if got := normalizePlanStatus(raw); got != want {
			t.Errorf("normalizePlanStatus(%q)=%q, want %q", raw, got, want)
		}
	}
}