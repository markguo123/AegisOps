package gatewayresolver

import (
	"context"

	"github.com/k8s-ai/k8s-ai/internal/executor"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// ExecObservation is the safe target fact produced inside Gateway. It contains
// neither a Pod document nor command arguments. It is not execution authority:
// the API must persist and bind it to the observing lease before issuing a card.
type ExecObservation struct {
	PodUID            string `json:"podUid"`
	Container         string `json:"container"`
	ContainerID       string `json:"containerId"`
	IsolationSnapshot string `json:"isolationSnapshot"`
	Verb              string `json:"verb"`
}

// ObserveExec performs only a precise Pod GET and fixed access reviews with the
// Gateway-held target identity. The caller must authorize the observation lease
// first; this reader deliberately has no upgrade or arbitrary review interface.
// Upgrade authorization and instance binding are checked again at dispatch.
func (ClientPodReader) ObserveExec(ctx context.Context, config *rest.Config, namespace, pod, container, verb string) (ExecObservation, error) {
	if config == nil || namespace == "" || pod == "" || (verb != "create" && verb != "get") {
		return ExecObservation{}, ErrDenied
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return ExecObservation{}, ErrUnavailable
	}
	current, err := client.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil || current == nil || current.Namespace != namespace || current.Name != pod {
		return ExecObservation{}, ErrDenied
	}
	// An absent container is resolvable only for a single-container Pod. Never
	// choose the first of several candidates or inspect a different Pod.
	if container == "" {
		if len(current.Spec.Containers) != 1 {
			return ExecObservation{}, ErrDenied
		}
		container = current.Spec.Containers[0].Name
	}
	instance, err := podContainer(current, container)
	if err != nil || instance.UID == "" || instance.ContainerID == "" {
		return ExecObservation{}, ErrDenied
	}
	snapshot, err := executor.CheckPodExecIsolation(current, container)
	if err != nil || snapshot == "" {
		return ExecObservation{}, ErrDenied
	}
	for _, review := range []struct{ verb, resource string }{{"get", "pods"}, {verb, "pods/exec"}} {
		allowed, err := executor.ReviewAccess(ctx, client.AuthorizationV1().SelfSubjectAccessReviews(), review.verb, "", review.resource, namespace, pod)
		if err != nil {
			return ExecObservation{}, ErrUnavailable
		}
		if !allowed {
			return ExecObservation{}, ErrDenied
		}
	}
	return ExecObservation{PodUID: instance.UID, Container: container, ContainerID: instance.ContainerID, IsolationSnapshot: snapshot, Verb: verb}, nil
}
