package executionworker

import (
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// Pod exec and its read-only preparation probe share one frozen target shape.
// The API mints the lease only from these fields, so Gateway can bind every
// upgrade to the exact Pod UID, container and full argv digest.
const (
	PodExecToolName        = "exec_pod"
	PreparePodExecToolName = "prepare_pod_exec"
)

type podExecTarget struct {
	ClusterID  string `json:"clusterId"`
	Namespace  string `json:"namespace"`
	Kind       string `json:"kind"`
	Group      string `json:"group"`
	Resource   string `json:"resource"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Container  string `json:"container"`
	PodUID     string `json:"podUid"`
	ArgvDigest string `json:"argvDigest"`
}

// podExecSpec reuses the existing tool decoder for the frozen arguments. The
// digest is recomputed from the normalized argv instead of trusted as input.
func podExecSpec(spec store.ExecutionSpec) (podExecTarget, error) {
	var target podExecTarget
	if spec.ExecutorType != "cluster_tool" || spec.ToolVersion != "1" || (spec.ToolName != PodExecToolName && spec.ToolName != PreparePodExecToolName) {
		return target, errUnsupportedClusterSpec
	}
	if !decodeObject(spec.Target, &target) {
		return target, errUnsupportedClusterSpec
	}
	request, err := cmdplan.DecodePodExec([]byte(spec.Arguments))
	if err != nil {
		return target, errUnsupportedClusterSpec
	}
	if target.ClusterID == "" || target.Namespace == "" || target.Name == "" || target.Kind != "Pod" || target.Group != "" || target.Resource != "pods" || target.UID == "" || target.PodUID != target.UID || target.Container == "" || target.ArgvDigest == "" {
		return target, errUnsupportedClusterSpec
	}
	if request.Namespace != target.Namespace || request.Pod != target.Name || request.Container != "" && request.Container != target.Container {
		return target, errUnsupportedClusterSpec
	}
	if cmdplan.ArgvDigest(request.Argv) != target.ArgvDigest {
		return target, errUnsupportedClusterSpec
	}
	return target, nil
}