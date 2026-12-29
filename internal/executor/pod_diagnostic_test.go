package executor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestGetPodStatusBoundsDiagnostic(t *testing.T) {
	for _, size := range []int{0, 20 << 10} {
		pod := &corev1.Pod{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "app", UID: "pod-uid"},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, Message: strings.Repeat("x", size)}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: "app", RestartCount: 4}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: "PASSWORD", Value: "fixture-cleartext"}}}}},
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/prod/pods/app" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pod)
		}))
		runner, err := NewGatewayObjectRunner(&rest.Config{Host: server.URL}, server.Client())
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		status, err := runner.GetPodStatus(t.Context(), "prod", "app")
		server.Close()
		if err != nil || !status.Found || status.UID != "pod-uid" || status.Phase != "Running" {
			t.Fatalf("missing Pod identity or phase: %+v, %v", status, err)
		}
		raw := string(status.PodDiagnostic)
		if size != 0 {
			if !status.PodDiagnosticTruncated || raw != "" {
				t.Fatal("oversized Pod diagnostic was retained")
			}
		} else if status.PodDiagnosticTruncated || !strings.Contains(raw, `"restartCount":4`) || strings.Contains(raw, "fixture-cleartext") {
			t.Fatalf("unexpected Pod diagnostic: %s", raw)
		}
	}
}
