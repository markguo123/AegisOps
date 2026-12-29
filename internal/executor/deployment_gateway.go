package executor

import (
	"net/http"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// NewGatewayObjectRunner binds the runner to Pods and Deployments through an authenticated Gateway transport.
func NewGatewayObjectRunner(config *rest.Config, client *http.Client) (*Runner, error) {
	typed, err := kubernetes.NewForConfigAndClient(config, client)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfigAndClient(config, client)
	if err != nil {
		return nil, err
	}
	version := appsv1.SchemeGroupVersion
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{version, corev1.SchemeGroupVersion})
	mapper.AddSpecific(version.WithKind("Deployment"), version.WithResource("deployments"),
		version.WithResource("deployment"), meta.RESTScopeNamespace)
	pods := corev1.SchemeGroupVersion
	mapper.AddSpecific(pods.WithKind("Pod"), pods.WithResource("pods"), pods.WithResource("pod"), meta.RESTScopeNamespace)
	return NewRunner(Options{Clientset: typed, Dynamic: dyn, Mapper: mapper}), nil
}
