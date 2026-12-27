package executor

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

type DeploymentScaleBinding struct {
	Namespace, Name, UID, ResourceVersion string
	Replicas                              int32
}

// singleDeploymentScale only recognizes the semantics the Worker already
// implements. Other kubectl forms keep their existing execution path.
func singleDeploymentScale(command string) (DeploymentScaleBinding, bool) {
	var target DeploymentScaleBinding
	pc, err := ParseCommandDetail(command)
	if err != nil || pc.IsShell {
		return target, false
	}
	var positional []string
	seen := make(map[string]string)
	for i := 1; i < len(pc.Argv); i++ {
		arg := pc.Argv[i]
		if !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		key, value, assigned := strings.Cut(arg, "=")
		if key == "-n" {
			key = "--namespace"
		}
		if key != "--namespace" && key != "--replicas" {
			return target, false
		}
		if _, exists := seen[key]; exists {
			return target, false
		}
		if !assigned {
			i++
			if i >= len(pc.Argv) {
				return target, false
			}
			value = pc.Argv[i]
		}
		seen[key] = value
	}
	if len(positional) < 2 || positional[0] != "scale" {
		return target, false
	}
	var kind, name string
	switch len(positional) {
	case 2:
		kind, name, _ = strings.Cut(positional[1], "/")
	case 3:
		kind, name = positional[1], positional[2]
	default:
		return target, false
	}
	switch kind {
	case "deployment", "deployments", "deploy", "deployment.apps", "deployments.apps":
	default:
		return target, false
	}
	namespace := seen["--namespace"]
	if namespace == "" {
		// The bound proxy kubeconfig does not set a context namespace.
		namespace = "default"
	}
	replicas, err := strconv.ParseInt(seen["--replicas"], 10, 32)
	if err != nil || replicas < 0 || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return target, false
	}
	return DeploymentScaleBinding{Namespace: namespace, Name: name, Replicas: int32(replicas)}, true
}

func (r *Runner) bindDeploymentScale(ctx context.Context, target DeploymentScaleBinding) (DeploymentScaleBinding, error) {
	if r.cs == nil {
		return target, fmt.Errorf("TOOL_UNAVAILABLE: Deployment binding requires the cluster client")
	}
	path := "/apis/apps/v1/namespaces/" + target.Namespace + "/deployments/" + target.Name
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return target, err
	}
	if err := r.requestCheck(req); err != nil {
		return target, err
	}
	dep, err := r.cs.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
	if err != nil {
		return target, err
	}
	if dep.UID == "" || dep.ResourceVersion == "" || dep.DeletionTimestamp != nil {
		return target, fmt.Errorf("CONFLICT: Deployment identity is unavailable")
	}
	if target.UID != "" && (target.UID != string(dep.UID) || target.ResourceVersion != dep.ResourceVersion) {
		return target, fmt.Errorf("CONFLICT: Deployment changed after approval")
	}
	target.UID, target.ResourceVersion = string(dep.UID), dep.ResourceVersion
	return target, nil
}

func PreparedDeploymentScale(ctx context.Context, cluster string) (DeploymentScaleBinding, bool) {
	p, ok := ctx.Value(kubectlPermitKey{}).(*kubectlPermit)
	if !ok || p.scale == nil || cluster == "" || p.runner.targetID != cluster {
		return DeploymentScaleBinding{}, false
	}
	return *p.scale, true
}

func PreparedScaleMatchesCommand(ctx context.Context, command string) bool {
	p, ok := ctx.Value(kubectlPermitKey{}).(*kubectlPermit)
	return ok && p.scale != nil && p.digest == sha256.Sum256([]byte(command))
}

func (r *Runner) PreparedScale(ctx context.Context) (DeploymentScaleBinding, bool) {
	p, ok := ctx.Value(kubectlPermitKey{}).(*kubectlPermit)
	if !ok || p.runner != r || p.scale == nil {
		return DeploymentScaleBinding{}, false
	}
	return *p.scale, true
}
