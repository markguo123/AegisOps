package executor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
)

// unprovableReq 返回一条结构合法但只读性无法证明的诊断（ls -R 不在自动证明集合）。
func unprovableReq() cmdplan.PodExecRequest {
	return cmdplan.PodExecRequest{Namespace: "team", Pod: "api", Argv: []string{"ls", "-R", "/app"}}
}

// approveAndExec 走完整的"准备 → 真人批准 → 执行"链路，返回执行结果。
func approveAndExec(t *testing.T, r *Runner, req cmdplan.PodExecRequest, user, session string) Result {
	t.Helper()
	ctx, err := r.PreparePodExec(context.Background(), req, user, session)
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(ctx) {
		t.Fatal("unprovable diagnostic must require approval before any lease exists")
	}
	ctx, err = r.ApprovePodExec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.ExecPod(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPodExecReadOnlyLeaseWindow(t *testing.T) {
	r, cs, _, _ := execFixture(t)
	req := unprovableReq()
	first := approveAndExec(t, r, req, "u", "s")
	if first.LeaseID == "" || first.LeaseRemainingCalls != r.execLease.maxCalls {
		t.Fatalf("批准执行后应签发租约: %+v", first)
	}
	// 同会话、同目标、同命令族的后续诊断不再要求审批。
	ctx, err := r.PreparePodExec(context.Background(), req, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if r.PodExecRequiresApproval(ctx) || !r.PodExecLeaseAllows(ctx) {
		t.Fatal("lease window must skip per-call approval")
	}
	res, err := r.ExecPod(ctx, req)
	if err != nil {
		t.Fatalf("lease execution failed: %v", err)
	}
	if res.LeaseID != first.LeaseID || res.LeaseRemainingCalls != first.LeaseRemainingCalls-1 {
		t.Fatalf("lease accounting wrong: %+v", res)
	}

	// 跨会话不命中同一租约。
	otherSession, err := r.PreparePodExec(context.Background(), req, "u", "s2")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(otherSession) || r.PodExecLeaseAllows(otherSession) {
		t.Fatal("lease must not cross sessions")
	}

	// 跨 Pod 不命中（租约绑定目标 Pod）。
	second := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "team", UID: types.UID("uid-2")},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ContainerID: "container://2", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
	}
	if _, err := cs.CoreV1().Pods("team").Create(context.Background(), second, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	crossPod := unprovableReq()
	crossPod.Pod = "other"
	crossPodCtx, err := r.PreparePodExec(context.Background(), crossPod, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(crossPodCtx) || r.PodExecLeaseAllows(crossPodCtx) {
		t.Fatal("lease must not cross pods")
	}
	if _, err := r.ExecPod(crossPodCtx, crossPod); err == nil {
		t.Fatal("cross-pod diagnostic executed without consent")
	}

	// 跨命令族不命中（租约按程序族签发）。
	otherProgram := unprovableReq()
	otherProgram.Argv = []string{"du", "-sh", "/app"}
	otherCtx, err := r.PreparePodExec(context.Background(), otherProgram, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(otherCtx) {
		t.Fatal("lease must not authorize another program family")
	}
}

func TestPodExecLeaseInvalidatedByPodRecreate(t *testing.T) {
	r, cs, _, _ := execFixture(t)
	req := unprovableReq()
	approveAndExec(t, r, req, "u", "s")

	pod, err := cs.CoreV1().Pods("team").Get(context.Background(), "api", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.UID = "uid-recreated"
	if _, err := cs.CoreV1().Pods("team").Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	ctx, err := r.PreparePodExec(context.Background(), req, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(ctx) || r.PodExecLeaseAllows(ctx) {
		t.Fatal("lease must expire when the Pod UID changes")
	}
	if _, err := r.ExecPod(ctx, req); err == nil {
		t.Fatal("recreated target executed without fresh consent")
	}
}

func TestPodExecLeaseNeverCoversWrites(t *testing.T) {
	r, _, _, _ := execFixture(t)
	approveAndExec(t, r, unprovableReq(), "u", "s")

	write := cmdplan.PodExecRequest{Namespace: "team", Pod: "api", Argv: []string{"mysql", "-e", "DROP TABLE payments"}}
	if _, err := r.PreparePodExec(context.Background(), write, "u", "s"); err == nil {
		t.Fatal("lease must not admit a write payload")
	}
}

func TestPodExecLeaseCallBudget(t *testing.T) {
	r, _, _, _ := execFixture(t)
	r.execLease.maxCalls = 2
	req := unprovableReq()
	approveAndExec(t, r, req, "u", "s")

	for i := 0; i < 2; i++ {
		ctx, err := r.PreparePodExec(context.Background(), req, "u", "s")
		if err != nil {
			t.Fatal(err)
		}
		if r.PodExecRequiresApproval(ctx) {
			t.Fatalf("call %d should still be covered by the lease", i+1)
		}
		if _, err := r.ExecPod(ctx, req); err != nil {
			t.Fatalf("call %d failed: %v", i+1, err)
		}
	}
	ctx, err := r.PreparePodExec(context.Background(), req, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(ctx) {
		t.Fatal("exhausted lease must require approval again")
	}
	if _, err := r.ExecPod(ctx, req); err == nil {
		t.Fatal("exhausted lease executed without consent")
	}
}

func TestPodExecLeaseOutputBound(t *testing.T) {
	r, _, _, _ := execFixture(t)
	r.execLease.maxOutputBytes = 8
	approveAndExec(t, r, unprovableReq(), "u", "s")
	ctx, err := r.PreparePodExec(context.Background(), unprovableReq(), "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.ExecPod(ctx, unprovableReq())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Fatalf("lease output bound not applied: %+v", res)
	}
}

func TestPodExecLeaseRevokedByRBAC(t *testing.T) {
	r, cs, _, _ := execFixture(t)
	allowed := true
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
	})
	req := unprovableReq()
	approveAndExec(t, r, req, "u", "s")

	allowed = false
	if _, err := r.PreparePodExec(context.Background(), req, "u", "s"); err == nil {
		t.Fatal("revoked RBAC must fail preparation")
	}
	allowed = true
	ctx, err := r.PreparePodExec(context.Background(), req, "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(ctx) {
		t.Fatal("RBAC revocation must invalidate the lease")
	}
}

func TestPodExecLeaseExplicitRevocation(t *testing.T) {
	r, _, _, _ := execFixture(t)
	approveAndExec(t, r, unprovableReq(), "u", "s")
	if n := r.RevokePodExecLeases("s"); n != 1 {
		t.Fatalf("revoked leases = %d, want 1", n)
	}
	ctx, err := r.PreparePodExec(context.Background(), unprovableReq(), "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(ctx) {
		t.Fatal("explicitly revoked lease still authorized the call")
	}
}

func TestPodExecLeaseExpiresByTTL(t *testing.T) {
	r, _, _, _ := execFixture(t)
	r.execLease.ttl = time.Millisecond
	approveAndExec(t, r, unprovableReq(), "u", "s")
	time.Sleep(5 * time.Millisecond)
	ctx, err := r.PreparePodExec(context.Background(), unprovableReq(), "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if !r.PodExecRequiresApproval(ctx) {
		t.Fatal("expired lease still authorized the call")
	}
}

func TestPodExecLeaseDisclosureAndResultText(t *testing.T) {
	r, _, _, _ := execFixture(t)
	ctx, err := r.PreparePodExec(context.Background(), unprovableReq(), "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.PodExecLeaseDisclosure(ctx); !strings.Contains(got, "只读租约") || !strings.Contains(got, "ls") {
		t.Fatalf("approval disclosure missing lease scope: %q", got)
	}
	ctx, err = r.ApprovePodExec(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ExecPod(ctx, unprovableReq()); err != nil {
		t.Fatal(err)
	}
	// 命中租约后再次准备，披露应改为剩余次数。
	hit, err := r.PreparePodExec(context.Background(), unprovableReq(), "u", "s")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.PodExecLeaseDisclosure(hit); !strings.Contains(got, "剩余") {
		t.Fatalf("lease-hit disclosure missing remaining calls: %q", got)
	}
}
