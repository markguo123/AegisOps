package executor

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

type PodEventSample struct {
	Items      []map[string]any `json:"items"`
	Incomplete bool             `json:"incomplete"`
}

// ReadPodEvents observes one bounded event page, matching the exact Pod UID again
// before presenting data returned by the cluster.
func (r *Runner) ReadPodEvents(ctx context.Context, namespace, name, uid string) (PodEventSample, error) {
	if namespace == "" || name == "" || uid == "" {
		return PodEventSample{}, errors.New("Pod event query requires namespace, name and UID")
	}
	return r.readEventPage(ctx, namespace, model.KubernetesEventFilter{Kind: "Pod", Name: name, UID: uid}, 10, true)
}

func (r *Runner) ReadNamespaceEvents(ctx context.Context, namespace string, query model.KubernetesEventQuery) (PodEventSample, error) {
	if namespace == "" {
		return PodEventSample{}, errors.New("event query requires a namespace")
	}
	filter, limit, err := query.Filter(time.Now().UTC())
	if err != nil {
		return PodEventSample{}, err
	}
	return r.readEventPage(ctx, namespace, filter, limit, false)
}

func (r *Runner) readEventPage(ctx context.Context, namespace string, filter model.KubernetesEventFilter, limit int, requireObjectNamespace bool) (PodEventSample, error) {
	options := metav1.ListOptions{Limit: 100}
	if filter.UID != "" {
		options.FieldSelector = fields.OneTermEqualSelector("involvedObject.uid", filter.UID).String()
	}
	events, err := r.cs.CoreV1().Events(namespace).List(ctx, options)
	if err != nil {
		return PodEventSample{}, err
	}
	observed := make([]corev1.Event, 0, len(events.Items))
	for _, event := range events.Items {
		if event.Namespace == namespace && (!requireObjectNamespace || event.InvolvedObject.Namespace == namespace) {
			observed = append(observed, event)
		}
	}
	items, limited := model.RecentKubernetesEvents(observed, filter, limit)
	result := PodEventSample{Items: items, Incomplete: limited || events.Continue != ""}
	for len(result.Items) != 0 {
		encoded, err := json.Marshal(result.Items)
		if err != nil {
			return PodEventSample{}, err
		}
		if len(encoded) <= 8<<10 {
			break
		}
		result.Items = result.Items[:len(result.Items)-1]
		result.Incomplete = true
	}
	return result, nil
}
