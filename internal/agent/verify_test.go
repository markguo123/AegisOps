package agent

import (
	"encoding/json"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func kubectlCall(id, command string) llm.ToolCall {
	return llm.ToolCall{ID: id, Name: "kubectl", Arguments: json.RawMessage(`{"command":"` + command + `"}`)}
}

func TestTrackVerificationRegistersWriteAndClearsOnReadback(t *testing.T) {
	pending := map[string]executor.VerificationTarget{}
	write := kubectlCall("c1", "kubectl scale deployment/payment-api -n production --replicas=5")
	tr := tools.ToolResult{Data: executor.Result{
		ExitCode: 0,
		VerificationTarget: &executor.VerificationTarget{
			Kind: "deployment", Namespace: "production", Name: "payment-api", Operation: "scale",
		},
	}}
	trackVerification(write, tr, pending)
	if len(pending) != 1 {
		t.Fatalf("写成功应登记待验证目标，pending=%v", pending)
	}
	readback := kubectlCall("c2", "kubectl get deployment payment-api -n production")
	trackVerification(readback, tools.ToolResult{Data: executor.Result{ExitCode: 0}}, pending)
	if len(pending) != 0 {
		t.Fatalf("只读回读后应清除待验证目标，pending=%v", pending)
	}
}

func TestTrackVerificationIgnoresFailedOrTimedOutWrite(t *testing.T) {
	for _, res := range []executor.Result{
		{ExitCode: 1, VerificationTarget: &executor.VerificationTarget{Kind: "deployment", Name: "web"}},
		{ExitCode: 0, TimedOut: true, VerificationTarget: &executor.VerificationTarget{Kind: "deployment", Name: "web"}},
	} {
		pending := map[string]executor.VerificationTarget{}
		trackVerification(kubectlCall("c1", "kubectl scale deployment/web --replicas=2"), tools.ToolResult{Data: res}, pending)
		if len(pending) != 0 {
			t.Fatalf("失败/超时写入不应登记待验证：%+v", res)
		}
	}
}

func TestTrackVerificationCreateApplySkipsExecutorVerified(t *testing.T) {
	pending := map[string]executor.VerificationTarget{}
	tr := tools.ToolResult{Data: map[string]any{
		"mode": tools.CreateModeApply,
		"objects": []map[string]any{
			{"status": "applied", "kind": "Deployment", "name": "web", "namespace": "team-a"},
			{"status": "applied", "kind": "Service", "name": "web-svc", "namespace": "team-a", "verify": map[string]any{"ready": true}},
			{"status": "failed", "kind": "ConfigMap", "name": "web-cfg"},
		},
	}}
	trackVerification(llm.ToolCall{ID: "c1", Name: "create_resource", Arguments: json.RawMessage(`{"mode":"apply"}`)}, tr, pending)
	if len(pending) != 1 {
		t.Fatalf("只应登记未带执行器 verify 的成功创建，pending=%v", pending)
	}
	if _, ok := pending[verificationKey("Deployment", "team-a", "web")]; !ok {
		t.Fatalf("缺少 web 待验证项：%v", pending)
	}
}

func TestTrackVerificationReadbackNamespaceMismatchKeepsPending(t *testing.T) {
	pending := map[string]executor.VerificationTarget{}
	trackVerification(kubectlCall("c1", "kubectl scale deployment/web -n team-a --replicas=2"), tools.ToolResult{Data: executor.Result{
		ExitCode:           0,
		VerificationTarget: &executor.VerificationTarget{Kind: "deployment", Namespace: "team-a", Name: "web"},
	}}, pending)
	trackVerification(kubectlCall("c2", "kubectl get deployment web -n team-b"), tools.ToolResult{Data: executor.Result{ExitCode: 0}}, pending)
	if len(pending) != 1 {
		t.Fatalf("不同 namespace 的同名回读不应清除待验证项：%v", pending)
	}
}