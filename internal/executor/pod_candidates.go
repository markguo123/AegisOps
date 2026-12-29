package executor

import (
	"context"
	"sort"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type PodCandidates struct {
	Items      []map[string]any `json:"items"`
	Incomplete bool             `json:"incomplete"`
}

// FindPodCandidates examines one bounded page in the authorized namespace.
func (r *Runner) FindPodCandidates(ctx context.Context, namespace, prefix string) (PodCandidates, error) {
	targetNamespace := namespace
	if namespace == "*" {
		targetNamespace = metav1.NamespaceAll
	}
	pods, err := r.cs.CoreV1().Pods(targetNamespace).List(ctx, metav1.ListOptions{Limit: 100})
	if err != nil {
		return PodCandidates{}, err
	}
	sort.Slice(pods.Items, func(i, j int) bool {
		a, b := pods.Items[i], pods.Items[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Namespace < b.Namespace
	})
	result := PodCandidates{Items: make([]map[string]any, 0), Incomplete: pods.Continue != ""}
	var exact []map[string]any
	for _, pod := range pods.Items {
		if pod.Namespace == "" || (namespace != "*" && pod.Namespace != namespace) {
			continue
		}
		if pod.Name == prefix {
			item := model.SummarizePodListItem(pod)
			item["match"] = "exact"
			if len(exact) < 20 {
				exact = append(exact, item)
			} else {
				result.Incomplete = true
			}
			continue
		}
		if strings.HasPrefix(pod.Name, prefix+"-") {
			if len(result.Items) == 20 {
				result.Incomplete = true
				continue
			}
			item := model.SummarizePodListItem(pod)
			item["match"] = "name_prefix"
			result.Items = append(result.Items, item)
		}
	}
	if len(exact) != 0 {
		result.Items = exact
	}
	return result, nil
}
