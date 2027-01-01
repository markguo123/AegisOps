package tools

import "testing"

func TestPlatformDenialSource(t *testing.T) {
	for _, message := range []string{"target access denied", "invalid execution binding", "invalid request set binding", "Error: TARGET_ACCESS_DENIED: malformed target request", "Error from server: SCOPE_DENIED: bound target denied"} {
		if got := classifyToolError(message); got != ErrorScopeDenied {
			t.Fatalf("%q: %s", message, got)
		}
	}
	if got := classifyToolError("Error from server (Forbidden): pods is forbidden"); got != ErrorUpstreamDenied {
		t.Fatal(got)
	}
}
