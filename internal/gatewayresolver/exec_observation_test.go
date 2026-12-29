package gatewayresolver

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestGatewayExecObservation(t *testing.T) {
	for _, tc := range []struct {
		name, container, verb string
		mutate                func(*corev1.Pod)
		deny, unavailable     string
		wantError             error
		wantReviews           int
	}{
		{name: "default container SPDY", verb: "create", wantReviews: 2},
		{name: "explicit container WebSocket", container: "app", verb: "get", wantReviews: 2},
		{name: "read denied", verb: "create", deny: "pods", wantError: ErrDenied, wantReviews: 1},
		{name: "exec denied", verb: "create", deny: "pods/exec", wantError: ErrDenied, wantReviews: 2},
		{name: "unknown RBAC", verb: "create", unavailable: "pods/exec", wantError: ErrUnavailable, wantReviews: 2},
		{name: "ambiguous container", verb: "create", mutate: func(p *corev1.Pod) { p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "sidecar"}) }, wantError: ErrDenied},
		{name: "missing instance", verb: "create", mutate: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "" }, wantError: ErrDenied},
		{name: "stopped container", verb: "create", mutate: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Running = nil }, wantError: ErrDenied},
		{name: "unknown container", verb: "create", container: "missing", wantError: ErrDenied},
		{name: "host isolation denied", verb: "create", mutate: func(p *corev1.Pod) { p.Spec.HostPID = true }, wantError: ErrDenied},
		{name: "missing UID", verb: "create", mutate: func(p *corev1.Pod) { p.UID = "" }, wantError: ErrDenied},
		{name: "wrong Pod", verb: "create", mutate: func(p *corev1.Pod) { p.Name = "other" }, wantError: ErrDenied},
		{name: "wrong namespace", verb: "create", mutate: func(p *corev1.Pod) { p.Namespace = "other" }, wantError: ErrDenied},
		{name: "deleting Pod", verb: "create", mutate: func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now }, wantError: ErrDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod", UID: "pod-uid", Annotations: map[string]string{"untrusted": "private-marker"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: "PASSWORD", Value: "private-marker"}}}}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "app", ContainerID: "containerd://1", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
			if tc.mutate != nil {
				tc.mutate(&pod)
			}
			var reviews []authorizationv1.ResourceAttributes
			gets := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/prod/pods/api" && r.URL.RawQuery == "":
					gets++
					_ = json.NewEncoder(w).Encode(pod)
				case r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
					var review authorizationv1.SelfSubjectAccessReview
					if err := json.NewDecoder(r.Body).Decode(&review); err != nil || review.Spec.ResourceAttributes == nil {
						t.Errorf("invalid review: %v", err)
						w.WriteHeader(400)
						return
					}
					a := *review.Spec.ResourceAttributes
					reviews = append(reviews, a)
					resource := a.Resource
					if a.Subresource != "" {
						resource += "/" + a.Subresource
					}
					if resource == tc.unavailable {
						w.WriteHeader(503)
						return
					}
					review.TypeMeta = metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectAccessReview"}
					review.Status.Allowed = resource != tc.deny
					_ = json.NewEncoder(w).Encode(review)
				default:
					t.Errorf("observation attempted an unexpected target request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(403)
				}
			}))
			defer server.Close()
			config := &rest.Config{Host: server.URL}
			config.ContentType, config.AcceptContentTypes = "application/json", "application/json"
			got, err := (ClientPodReader{}).ObserveExec(t.Context(), config, "prod", "api", tc.container, tc.verb)
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("error=%v want=%v", err, tc.wantError)
			}
			if gets != 1 || len(reviews) != tc.wantReviews {
				t.Fatalf("Pod GETs=%d reviews=%d", gets, len(reviews))
			}
			for i, a := range reviews {
				verb, subresource := "get", ""
				if i == 1 {
					verb, subresource = tc.verb, "exec"
				}
				if a.Verb != verb || a.Group != "" || a.Resource != "pods" || a.Subresource != subresource || a.Namespace != "prod" || a.Name != "api" {
					t.Fatalf("unbound review: %+v", a)
				}
			}
			if err != nil {
				if got != (ExecObservation{}) {
					t.Fatalf("failed observation returned facts: %+v", got)
				}
				return
			}
			if got.PodUID != "pod-uid" || got.Container != "app" || got.ContainerID != "containerd://1" || got.Verb != tc.verb || got.IsolationSnapshot == "" {
				t.Fatalf("incomplete observation: %+v", got)
			}
			raw, err := json.Marshal(got)
			if err != nil || strings.Contains(string(raw), "private-marker") || strings.Contains(string(raw), "PASSWORD") {
				t.Fatal("observation leaked Pod fields")
			}
		})
	}
}

func TestGatewayExecObservationRejectsInvalidVerbBeforeTargetAccess(t *testing.T) {
	for _, verb := range []string{"", "list", "update", "delete", "watch"} {
		got, err := (ClientPodReader{}).ObserveExec(t.Context(), &rest.Config{Host: "https://invalid.invalid"}, "prod", "api", "app", verb)
		if !errors.Is(err, ErrDenied) || got != (ExecObservation{}) {
			t.Fatalf("verb=%q observation=%+v err=%v", verb, got, err)
		}
	}
}
