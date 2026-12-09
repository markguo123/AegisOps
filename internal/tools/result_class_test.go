package tools

import "testing"

func TestResultClassFourStates(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    ToolPresentation
		want string
	}{
		{"ok", ToolPresentation{Ok: true}, ResultClassDone},
		{"scope", ToolPresentation{ErrorCode: ErrorScopeDenied}, ResultClassBoundary},
		{"rbac", ToolPresentation{ErrorCode: ErrorRBACDenied}, ResultClassBoundary},
		{"auth", ToolPresentation{ErrorCode: ErrorAuthentication}, ResultClassBoundary},
		{"policy", ToolPresentation{ErrorCode: ErrorPolicyDenied}, ResultClassBoundary},
		{"unsupported", ToolPresentation{ErrorCode: ErrorUnsupported}, ResultClassBoundary},
		{"isolation", ToolPresentation{ErrorCode: ErrorTargetIsolation}, ResultClassBoundary},
		{"conflict", ToolPresentation{ErrorCode: ErrorConflict}, ResultClassBoundary},
		{"declined", ToolPresentation{Status: ToolStatusDenied}, ResultClassBoundary},
		{"timeout", ToolPresentation{ErrorCode: ErrorTimeout}, ResultClassTransient},
		{"cluster", ToolPresentation{ErrorCode: ErrorClusterUnavailable}, ResultClassTransient},
		{"busy", ToolPresentation{ErrorCode: ErrorExecutionBusy}, ResultClassTransient},
		{"tool error", ToolPresentation{ErrorCode: ErrorToolFailed}, ResultClassError},
		{"invalid", ToolPresentation{ErrorCode: ErrorInvalidArgument}, ResultClassError},
		{"unknown failure", ToolPresentation{}, ResultClassError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResultClass(tc.p); got != tc.want {
				t.Fatalf("ResultClass = %s, want %s", got, tc.want)
			}
		})
	}
}