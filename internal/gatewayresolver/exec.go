package gatewayresolver

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// PodContainer is the live instance binding Gateway observed for a container.
type PodContainer struct {
	UID               string
	ContainerID       string
	IsolationSnapshot string
}

// PodInstanceReader reads the target Pod through the Gateway-held credential.
// It exists so the binding check can be tested without a real API Server.
type PodInstanceReader interface {
	ContainerInstance(context.Context, *rest.Config, string, string, string) (PodContainer, error)
	CanExec(context.Context, *rest.Config, string, string, string) (bool, error)
}

type ClientPodReader struct{}

func (ClientPodReader) CanExec(ctx context.Context, config *rest.Config, verb, namespace, pod string) (bool, error) {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return false, err
	}
	return executor.ReviewAccess(ctx, client.AuthorizationV1().SelfSubjectAccessReviews(), verb, "", "pods/exec", namespace, pod)
}

func (ClientPodReader) ContainerInstance(ctx context.Context, config *rest.Config, namespace, pod, container string) (PodContainer, error) {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return PodContainer{}, err
	}
	current, err := client.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return PodContainer{}, err
	}
	instance, err := podContainer(current, container)
	if err != nil {
		return PodContainer{}, err
	}
	instance.IsolationSnapshot, err = executor.CheckPodExecIsolation(current, container)
	if err != nil {
		return PodContainer{}, err
	}
	return instance, nil
}

func podContainer(pod *corev1.Pod, container string) (PodContainer, error) {
	if pod == nil || container == "" {
		return PodContainer{}, ErrDenied
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != container {
			continue
		}
		if status.ContainerID == "" || status.State.Running == nil {
			return PodContainer{}, ErrDenied
		}
		return PodContainer{UID: string(pod.UID), ContainerID: status.ContainerID}, nil
	}
	return PodContainer{}, ErrDenied
}

// ExecAuthorizer turns a controlled pods/exec upgrade into a bound access
// decision. The live Pod, the API lease and the repeated Validate all have to
// agree, and the target credential never leaves Gateway.
type ExecAuthorizer struct {
	Authority   HTTPAuthority
	Credentials Credentials
	Identity    workloadidentity.Authenticator
	Pods        PodInstanceReader
}

var _ k8sgateway.ExecAccessAuthorizer = ExecAuthorizer{}

type execBinding struct {
	leaseID, executionID, specDigest string
	permitID, dispatchID             string
	generation                       int64
}

func (a ExecAuthorizer) AuthorizeExec(request *http.Request) (k8sgateway.ExecProxyAccess, error) {
	if a.Credentials == nil || a.Pods == nil || a.Identity.Audience != "gateway" || request == nil || request.URL == nil || request.Method != http.MethodGet && request.Method != http.MethodPost || request.URL.IsAbs() || request.URL.RawPath != "" || request.URL.Path != request.URL.EscapedPath() || strings.Contains(request.URL.Path, "//") || strings.Contains(request.URL.Path, "..") {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	binding, ok := execHeaders(request)
	if !ok {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	identity, err := a.Identity.Authenticate(request.Context(), request.TLS)
	if err != nil {
		return k8sgateway.ExecProxyAccess{}, identityFailure(err)
	}
	if identity.Role != "tool-executor" {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	cluster, namespace, pod, container, argv, ok := execTarget(request)
	if !ok {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	digest := cmdplan.ArgvDigest(argv)
	if digest == "" {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	data, version, err := a.Credentials.ExecutionConfig(request.Context(), cluster)
	if err != nil {
		return k8sgateway.ExecProxyAccess{}, ErrUnavailable
	}
	defer clear(data)
	config, err := readTargetConfig(data)
	if err != nil {
		return k8sgateway.ExecProxyAccess{}, err
	}
	instance, err := a.Pods.ContainerInstance(request.Context(), config, namespace, pod, container)
	if err != nil || instance.UID == "" || instance.ContainerID == "" {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	verb := "create"
	if request.Method == http.MethodGet {
		verb = "get"
	}
	input := executioncontrol.TargetRequest{ExecutionID: binding.executionID, Generation: binding.generation, SpecDigest: binding.specDigest, ClusterID: cluster, Group: "", Resource: "pods", Subresource: "exec", Namespace: namespace, Name: pod, Verb: verb, PodUID: instance.UID, Container: container, ContainerID: instance.ContainerID, ArgvDigest: digest}
	decision, err := a.Authority.Authorize(request.Context(), binding.leaseID, input)
	if err != nil {
		return k8sgateway.ExecProxyAccess{}, err
	}
	if !execDecisionMatches(decision, input, version, holderFor(identity)) {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	if decision.Constraints.IsolationSnapshot != "" && decision.Constraints.IsolationSnapshot != instance.IsolationSnapshot {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	allowed, err := a.Pods.CanExec(request.Context(), config, verb, namespace, pod)
	if err != nil {
		return k8sgateway.ExecProxyAccess{}, ErrUnavailable
	}
	if !allowed {
		return k8sgateway.ExecProxyAccess{}, ErrDenied
	}
	until := decision.ExpiresAt
	return k8sgateway.ExecProxyAccess{LeaseID: binding.leaseID, ClusterID: cluster, Namespace: namespace, Pod: pod, PodUID: instance.UID, Container: container, ContainerID: instance.ContainerID, ArgvDigest: digest, ExpiresAt: until, Config: config, Admit: func(ctx context.Context) error {
		_, err := a.Authority.Admit(ctx, binding.leaseID, executioncontrol.DispatchAdmission{TargetRequest: input, PermitID: binding.permitID, DispatchID: binding.dispatchID, BodyDigest: digest})
		return err
	}, Validate: func(ctx context.Context) error {
		if _, err := a.Identity.Authenticate(ctx, request.TLS); err != nil {
			return identityFailure(err)
		}
		if !time.Now().Before(until) {
			return ErrDenied
		}
		current, err := a.Credentials.ExecutionVersion(ctx, cluster)
		if err != nil {
			return ErrUnavailable
		}
		if current != version {
			return ErrDenied
		}
		live, err := a.Pods.ContainerInstance(ctx, config, namespace, pod, container)
		if err != nil || live != instance {
			return ErrDenied
		}
		latest, err := a.Authority.Authorize(ctx, binding.leaseID, input)
		if err != nil {
			return err
		}
		if !execDecisionMatches(latest, input, version, holderFor(identity)) {
			return ErrDenied
		}
		return nil
	}}, nil
}

func execHeaders(request *http.Request) (execBinding, bool) {
	generation, err := strconv.ParseInt(request.Header.Get("X-AegisOps-Claim-Generation"), 10, 64)
	binding := execBinding{leaseID: request.Header.Get("X-AegisOps-Lease-ID"), executionID: request.Header.Get("X-AegisOps-Execution-ID"), specDigest: request.Header.Get("X-AegisOps-Spec-Digest"), generation: generation}
	binding.permitID = request.Header.Get("X-AegisOps-Permit-ID")
	binding.dispatchID = request.Header.Get("X-AegisOps-Dispatch-ID")
	if !workloadidentity.Identifier(binding.permitID) || !workloadidentity.Identifier(binding.dispatchID) {
		return execBinding{}, false
	}
	if err != nil || generation <= 0 || !workloadidentity.Identifier(binding.leaseID) || !workloadidentity.Identifier(binding.executionID) || binding.specDigest == "" {
		return execBinding{}, false
	}
	return binding, true
}

// execTarget parses only the dedicated controlled exec path and an exact
// non-interactive query. Anything else is denied before any Pod read.
func execTarget(request *http.Request) (cluster, namespace, pod, container string, argv []string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(request.URL.Path, "/gateway/v1/clusters/"), "/")
	if len(parts) != 8 || parts[1] != "api" || parts[2] != "v1" || parts[3] != "namespaces" || parts[5] != "pods" || parts[7] != "exec" {
		return "", "", "", "", nil, false
	}
	cluster, namespace, pod = parts[0], parts[4], parts[6]
	if !workloadidentity.Identifier(cluster) || !workloadidentity.Identifier(namespace) || !workloadidentity.Identifier(pod) {
		return "", "", "", "", nil, false
	}
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		return "", "", "", "", nil, false
	}
	for key, values := range query {
		switch key {
		case "command":
			if len(values) == 0 || len(values) > 128 {
				return "", "", "", "", nil, false
			}
		case "container", "stdin", "tty":
			if len(values) != 1 {
				return "", "", "", "", nil, false
			}
		case "stdout", "stderr":
			if len(values) != 1 || values[0] != "true" && values[0] != "false" {
				return "", "", "", "", nil, false
			}
		default:
			return "", "", "", "", nil, false
		}
	}
	if query.Get("stdin") != "false" || query.Get("tty") != "false" || query.Get("container") == "" || len(query["command"]) == 0 {
		return "", "", "", "", nil, false
	}
	return cluster, namespace, pod, query.Get("container"), query["command"], true
}

func execDecisionMatches(decision *executioncontrol.TargetDecision, input executioncontrol.TargetRequest, version, holder string) bool {
	if decision == nil {
		return false
	}
	c := decision.Constraints
	return c.Subresource == "exec" && slices.Contains(c.Verbs, input.Verb) && c.ClaimGeneration == input.Generation && c.SpecDigest == input.SpecDigest && c.CredentialVersion == version && c.WorkerID == holder && c.ActorID != "" && c.Group == "" && c.Resource == "pods" && c.Namespace == input.Namespace && c.Name == input.Name && c.PodUID == input.PodUID && c.Container == input.Container && c.ContainerID == input.ContainerID && c.ArgvDigest == input.ArgvDigest
}
