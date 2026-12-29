package executor

import (
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestReadNamespaceEventsAppliesFrozenFilters(t *testing.T) {
	now := time.Now()
	event := func(name, namespace, kind, object, uid, eventType string, age time.Duration) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: namespace},
			InvolvedObject: corev1.ObjectReference{Kind: kind, Name: object, UID: types.UID(uid)},
			Type:           eventType, Reason: name, LastTimestamp: metav1.NewTime(now.Add(-age)),
		}
	}
	client := fake.NewSimpleClientset(
		event("latest", "prod", "Pod", "api", "uid", "Warning", time.Second),
		event("recent", "prod", "Pod", "api", "uid", "Warning", 2*time.Second),
		event("old", "prod", "Pod", "api", "uid", "Warning", time.Hour),
		event("normal", "prod", "Pod", "api", "uid", "Normal", 0),
		event("other", "prod", "Deployment", "api", "uid", "Warning", 0),
		event("wrong-name", "prod", "Pod", "other", "uid", "Warning", 0),
		event("replaced", "prod", "Pod", "api", "old-uid", "Warning", 0),
		event("outside", "other", "Pod", "api", "uid", "Warning", 0),
	)
	runner := NewRunner(Options{Clientset: client})
	since, limit := int64(60), 1
	sample, err := runner.ReadNamespaceEvents(t.Context(), "prod", model.KubernetesEventQuery{Kind: "Pod", Name: "api", UID: "uid", Type: "Warning", SinceSeconds: &since, Limit: &limit})
	if err != nil || len(sample.Items) != 1 || sample.Items[0]["reason"] != "latest" || !sample.Incomplete {
		t.Fatalf("unexpected event sample: %+v, %v", sample, err)
	}
	action := client.Actions()[0].(k8stesting.ListAction)
	if action.GetNamespace() != "prod" || action.GetListRestrictions().Fields.String() != "involvedObject.uid=uid" {
		t.Fatalf("unexpected upstream event scope: %+v", action)
	}
}
