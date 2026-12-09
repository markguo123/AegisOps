package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestParseUsageDetails(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,
				"prompt_tokens_details":{"cached_tokens":64},
				"completion_tokens_details":{"reasoning_tokens":8}}}`))
	})
	resp, err := c.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.CachedTokens != 64 || resp.Usage.ReasoningTokens != 8 {
		t.Fatalf("usage details = %+v", resp.Usage)
	}
	if resp.Usage.PromptTokens != 100 || resp.Usage.TotalTokens != 120 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
}

func TestParseUsageDetailsAbsent(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okResponse("ok")))
	})
	resp, err := c.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.CachedTokens != 0 || resp.Usage.ReasoningTokens != 0 {
		t.Fatalf("missing details should stay zero: %+v", resp.Usage)
	}
}

func TestClassifyRequestStatus(t *testing.T) {
	cases := []struct {
		err  error
		want RequestStatus
	}{
		{nil, RequestSuccess},
		{context.Canceled, RequestAborted},
		{fmt.Errorf("wrap: %w", context.DeadlineExceeded), RequestAborted},
		{&APIError{StatusCode: http.StatusTooManyRequests}, RequestRateLimited},
		{fmt.Errorf("wrap: %w", &APIError{StatusCode: 429}), RequestRateLimited},
		{&APIError{StatusCode: 500}, RequestError},
		{errors.New("boom"), RequestError},
	}
	for _, tc := range cases {
		if got := ClassifyRequestStatus(tc.err); got != tc.want {
			t.Errorf("ClassifyRequestStatus(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}