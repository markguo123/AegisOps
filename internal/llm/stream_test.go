package llm

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestParseChatStreamSeparatesReasoningAndContent(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"先检查 Pod"}}]}`,
		`data: {"choices":[{"delta":{"content":"最终结论"}}]}`,
		"data: [DONE]",
	}, "\n")
	var events []StreamEvent
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(body))}
	result, err := parseChatStream(resp, func(event StreamEvent) { events = append(events, event) }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "最终结论" {
		t.Fatalf("content = %q", result.Content)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Type != StreamReasoningDelta || events[0].Text != "先检查 Pod" {
		t.Fatalf("reasoning event = %+v", events[0])
	}
	if events[1].Type != StreamContentDelta || events[1].Text != "最终结论" {
		t.Fatalf("content event = %+v", events[1])
	}
}

func TestParseChatStreamRejectsPortalAndAcceptsJSONCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body, answer string
		invalid                         bool
	}{
		{"portal", "text/html", "<html>portal-login-fixture</html>", "", true},
		{"unframed", "text/plain", "upstream login page", "", true},
		{"json", "application/json", `{"choices":[{"message":{"content":"model answer"},"finish_reason":"stop"}]}`, "model answer", false},
		{"empty-model-answer", "text/event-stream", "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\ndata: [DONE]\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: http.Header{"Content-Type": []string{tc.contentType}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			var streamed strings.Builder
			result, err := parseChatStream(resp, func(event StreamEvent) {
				if event.Type == StreamContentDelta {
					streamed.WriteString(event.Text)
				}
			}, nil)
			if tc.invalid {
				if err == nil || streamed.Len() != 0 {
					t.Fatal("non-model response accepted as an empty answer")
				}
				if strings.Contains(err.Error(), tc.body) {
					t.Fatal("upstream page leaked into error")
				}
				return
			}
			if err != nil || result.Content != tc.answer || streamed.String() != tc.answer || result.FinishReason != "stop" {
				t.Fatalf("completion lost: %+v %v", result, err)
			}
		})
	}
}
