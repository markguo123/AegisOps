package executor

import (
	"context"
	"fmt"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedauth "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

// CanI 对当前 kubeconfig/ServiceAccount 执行 SelfSubjectAccessReview。
// 这是执行前的可解释性辅助，不是权限来源；真正授权仍由 API Server 决定。
func (r *Runner) CanI(ctx context.Context, verb, group, resource, namespace, name string) (bool, error) {
	if r.cs == nil {
		return false, fmt.Errorf("authorization client is not assembled")
	}
	return ReviewAccess(ctx, r.cs.AuthorizationV1().SelfSubjectAccessReviews(), verb, group, resource, namespace, name)
}

// ReviewAccess checks the permission of the credential used by the review client.
func ReviewAccess(ctx context.Context, reviews typedauth.SelfSubjectAccessReviewInterface, verb, group, resource, namespace, name string) (bool, error) {
	review := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:      verb,
				Group:     group,
				Resource:  resource,
				Namespace: namespace,
				Name:      name,
			},
		},
	}
	if base, sub, ok := strings.Cut(resource, "/"); ok {
		review.Spec.ResourceAttributes.Resource = base
		review.Spec.ResourceAttributes.Subresource = sub
	}
	resp, err := reviews.Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("self subject access review: %w", err)
	}
	return resp.Status.Allowed, nil
}
