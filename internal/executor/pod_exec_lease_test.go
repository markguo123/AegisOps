package executor

import (
	"context"
	"testing"
)

func TestPodExecApprovalDoesNotAuthorizeLaterCommands(t *testing.T) {
	r, _, req, count := execFixture(t)
	req.Argv = []string{"ls", "-R", "/app"}
	approved := approvedFixture(t, r, req)
	_, err := r.ExecPod(approved, req)
	if err != nil {
		t.Fatal(err)
	}
	next, err := r.PreparePodExec(context.Background(), req, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ExecPod(next, req); err == nil || *count != 1 {
		t.Fatalf("subsequent request executed without approval: count=%d err=%v", *count, err)
	}
}
