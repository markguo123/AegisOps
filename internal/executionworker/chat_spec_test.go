package executionworker

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/store"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

func TestFreezeChatExecution(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "api", UID: "pod-uid"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "app", ContainerID: "containerd://instance", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}},
	})
	client.PrependReactor("create", "selfsubjectaccessreviews", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
	runner := executor.NewRunner(executor.Options{Clientset: client, RESTConfig: &rest.Config{Host: "https://unused.invalid"}})
	request := cmdplan.PodExecRequest{Namespace: "team", Pod: "api", Argv: []string{"id"}}
	ctx, err := runner.PreparePodExec(context.Background(), request, "owner", "session")
	if err != nil {
		t.Fatal(err)
	}
	base := store.ExecutionSpec{ExecutionID: "execution", SessionID: "session", ActorID: "owner",
		ToolCallID: "call", ApprovalID: "approval", CredentialVersion: "version", Target: "cluster"}
	preview := "kubectl exec -n team api -c app -- id"
	spec, err := FreezeChatExecution(ctx, base, preview)
	if err != nil || spec == nil {
		t.Fatalf("freeze: %+v %v", spec, err)
	}
	target, err := podExecSpec(*spec)
	if err != nil || target.PodUID != "pod-uid" || target.ContainerID != "containerd://instance" ||
		target.ClusterID != "cluster" || target.ArgvDigest != cmdplan.ArgvDigest(request.Argv) || spec.SpecDigest == "" {
		t.Fatalf("invalid worker binding: %+v %v", target, err)
	}
	if _, err := FreezeChatExecution(ctx, base, "kubectl exec -n team api -c app -- date"); err == nil {
		t.Fatal("changed argv accepted")
	}
	if absent, err := FreezeChatExecution(context.Background(), base, preview); err != nil || absent != nil {
		t.Fatalf("preview without prepared context produced a spec: %+v %v", absent, err)
	}
}

func TestFreezeChatDeploymentScale(t *testing.T) {
	const command = "kubectl -n team scale deployment api --replicas=3"
	ctx := context.Background()
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "api", UID: "deployment-uid", ResourceVersion: "301"},
	}
	client := fake.NewSimpleClientset(deployment)
	readChecks := 0
	runner := executor.NewRunner(executor.Options{
		TargetBound: true, TargetID: "cluster", Clientset: client,
		RESTConfig: &rest.Config{Host: "https://unused.invalid"},
		RequestCheck: func(r *http.Request) error {
			readChecks++
			if r.Method != http.MethodGet || r.URL.Path != "/apis/apps/v1/namespaces/team/deployments/api" {
				t.Fatalf("unexpected target read: %s %s", r.Method, r.URL.Path)
			}
			return nil
		},
	})
	prepared, err := runner.PrepareKubectl(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	base := store.ExecutionSpec{ExecutionID: "scale", SessionID: "session", ActorID: "owner",
		ToolCallID: "call", ApprovalID: "approval", CredentialVersion: "version", Target: "cluster"}
	spec, err := FreezeChatExecution(prepared, base, command)
	if err != nil || spec == nil {
		t.Fatalf("scale spec: %+v %v", spec, err)
	}
	target, replicas, err := clusterObjectSpec(*spec)
	if err != nil || replicas == nil || *replicas != 3 || target.UID != "deployment-uid" ||
		target.Namespace != "team" || target.Name != "api" || target.ResourceVersion != "301" ||
		target.ClusterID != "cluster" || spec.ToolName != "scale_deployment" || spec.SpecDigest == "" {
		t.Fatalf("invalid scale binding: %+v replicas=%v spec=%+v err=%v", target, replicas, spec, err)
	}
	if _, err := FreezeChatExecution(prepared, base, strings.Replace(command, "=3", "=4", 1)); err == nil {
		t.Fatal("changed replica count accepted")
	}
	deployment.ResourceVersion = "302"
	if _, err := client.AppsV1().Deployments("team").Update(ctx, deployment, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.AuthorizeKubectl(prepared, command); err == nil || !strings.Contains(err.Error(), "changed after approval") {
		t.Fatalf("changed resourceVersion accepted: %v", err)
	}
	if readChecks != 2 {
		t.Fatalf("target reads authorized %d times", readChecks)
	}
}
