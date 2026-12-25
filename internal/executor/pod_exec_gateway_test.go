package executor

import (
	corev1 "k8s.io/api/core/v1"
	"testing"
)

func TestGatewayExecIsolationReusesPreparationPolicy(t *testing.T) {
	pod := &corev1.Pod{}
	pod.UID = "pod-uid"
	pod.Spec.Containers = []corev1.Container{{Name: "app"}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://first", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	first, err := CheckPodExecIsolation(pod, "app")
	if err != nil || first == "" {
		t.Fatalf("isolated Pod snapshot: %q %v", first, err)
	}
	pod.Status.ContainerStatuses[0].RestartCount++
	second, err := CheckPodExecIsolation(pod, "app")
	if err != nil || second == first {
		t.Fatalf("container restart did not change snapshot: %v", err)
	}
	pod.Spec.HostNetwork = true
	if _, err := CheckPodExecIsolation(pod, "app"); err == nil {
		t.Fatal("host-network Pod passed isolation")
	}
}
