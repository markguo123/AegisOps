package service

import (
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

func TestDiagnosticMethodUsesCompletedReads(t *testing.T) {
	step := &session.Step{
		Type: session.StepTool, Status: session.StepDone, Tool: "get_logs",
		Params: `{"namespace":"apps","pod":"worker-0","instance":"previous","note":"all fixed"}`,
	}
	draft := diagnosticMethod([]*session.Step{step})
	if draft == nil || draft.Namespace != "apps" || draft.Workload != "worker-0" ||
		draft.Text != "容器重启后查看上一实例的日志，结合容器状态和事件核对退出原因。" {
		t.Fatalf("unexpected draft: %+v", draft)
	}
	secret := &session.Step{Type: session.StepTool, Tool: "get_resource", Params: `{"kind":"Secret"}`}
	if got := diagnosticMethod([]*session.Step{step, secret}); got != nil {
		t.Fatalf("secret turn returned a draft: %+v", got)
	}
	step.Status = session.StepFailed
	if got := diagnosticMethod([]*session.Step{step}); got != nil {
		t.Fatalf("failed read returned a draft: %+v", got)
	}
}
