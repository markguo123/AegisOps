package executionworker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
)

// KubectlReadVersion 是受控只读 kubectl 的契约版本。v3 只承载可证明只读的
// 有限请求集；未知版本一律拒绝，绝不回退到 v2 的专用执行通道。
const KubectlReadVersion = "3"

type kubectlReadTarget struct {
	ClusterID         string            `json:"clusterId"`
	RequestSetVersion int               `json:"requestSetVersion"`
	Requests          []requestset.Rule `json:"requests"`
}

type kubectlReadSpec struct {
	target  kubectlReadTarget
	set     requestset.Set
	command string
}

// decodeKubectlRead 只接受 API 冻结的规范命令与请求集。Worker 从规范命令
// 重新推导请求集并比对摘要，绝不信任自报的规则、路径或只读结论。
func decodeKubectlRead(spec store.ExecutionSpec) (kubectlReadSpec, error) {
	var read kubectlReadSpec
	if spec.ExecutorType != "cluster_tool" || spec.ToolName != KubectlToolName || spec.ToolVersion != KubectlReadVersion {
		return read, errUnsupportedClusterSpec
	}
	if !decodeObject(spec.Target, &read.target) {
		return read, errUnsupportedClusterSpec
	}
	var args struct {
		Command string `json:"command"`
	}
	if !decodeObject(spec.Arguments, &args) {
		return read, errUnsupportedClusterSpec
	}
	if read.target.ClusterID == "" || read.target.RequestSetVersion != requestset.Version || len(read.target.Requests) == 0 || args.Command == "" {
		return read, errUnsupportedClusterSpec
	}
	read.command = args.Command
	read.set = requestset.Set{RequestSetVersion: read.target.RequestSetVersion, Requests: read.target.Requests}
	if err := read.set.Validate(); err != nil {
		return read, errUnsupportedClusterSpec
	}
	analysis := cmdplan.Analyze(read.command)
	if !analysis.ProvablyReadOnly || len(analysis.Program.Commands) == 0 {
		return read, errUnsupportedClusterSpec
	}
	derived, canonical, err := requestset.Derive(analysis, "")
	if err != nil || canonical != read.command {
		return read, errUnsupportedClusterSpec
	}
	frozenDigest, err := read.set.Digest()
	if err != nil {
		return read, errUnsupportedClusterSpec
	}
	derivedDigest, err := derived.Digest()
	if err != nil || frozenDigest != derivedDigest {
		return read, errUnsupportedClusterSpec
	}
	return read, nil
}

// authorizeKubectlRead 对每条 primary 规则按当前业务授权复核。发现规则不授予
// 资源内容；related 规则只有显式 describe 依赖才会出现，目前不生成。
func authorizeKubectlRead(ctx context.Context, authorizer ClusterAuthorizer, actor string, read kubectlReadSpec) error {
	if authorizer == nil {
		return errors.New("cluster authorization unavailable")
	}
	for _, rule := range read.target.Requests {
		if rule.Subresource == "log" || rule.Group == "" && rule.Resource == "configmaps" {
			return errUnsupportedClusterSpec
		}
		if rule.Purpose != requestset.PurposePrimary {
			continue
		}
		namespace := rule.Namespace
		switch rule.Scope {
		case requestset.ScopeCluster:
			namespace = ""
		case requestset.ScopeAllNamespaces:
			namespace = "*"
		case requestset.ScopeNamespace:
		default:
			return errUnsupportedClusterSpec
		}
		action := authz.ActionRead
		if rule.Subresource == "log" {
			action = authz.ActionLogs
		}
		target := authz.Target{ClusterID: read.target.ClusterID, Namespace: namespace, ClusterScoped: rule.Scope == requestset.ScopeCluster,
			Resource: rule.Group + "/" + rule.Resource, Subresource: rule.Subresource, Name: rule.Name, Actions: []string{action}}
		if err := authorizer.Authorize(ctx, actor, target); err != nil {
			return err
		}
	}
	return nil
}

func (r ClusterLeaseResolver) resolveKubectlRead(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	read, err := decodeKubectlRead(claim.ExecutionSpec)
	if err != nil {
		return "", err
	}
	version, err := r.Credentials.ExecutionVersion(ctx, read.target.ClusterID)
	if err != nil {
		return "", err
	}
	if version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if err := authorizeKubectlRead(ctx, r.Authorizer, claim.ActorID, read); err != nil {
		return "", err
	}
	constraints := ClusterLeaseConstraints{
		ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation,
		SpecDigest: claim.SpecDigest, CredentialVersion: claim.CredentialVersion,
		RequestSetVersion: read.target.RequestSetVersion, Requests: read.target.Requests,
	}
	return r.createLease(ctx, claim, read.target.ClusterID, constraints)
}

// kubectlReadGatewayConfig 只改写 Gateway 源站路径并注入派发头。目标集群凭据
// 始终留在 Gateway 侧，Worker 只持有受限通道。
func (dispatcher ClusterDispatcher) kubectlReadGatewayConfig(ctx context.Context, request DispatchRequest, cluster string) (*rest.Config, error) {
	config, err := dispatcher.clusterReadGatewayConfig(ctx, cluster)
	if err != nil {
		return nil, err
	}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return readSetTransport{next: next, permit: request.Permit}
	})
	return config, nil
}

func (dispatcher ClusterDispatcher) clusterReadGatewayConfig(ctx context.Context, cluster string) (*rest.Config, error) {
	if dispatcher.Gateway == nil || !workloadidentity.Identifier(cluster) {
		return nil, errors.New("cluster access gateway unavailable")
	}
	config, err := dispatcher.Gateway(ctx)
	if err != nil || config == nil || config.TLSClientConfig.Insecure {
		return nil, errors.New("cluster access gateway unavailable")
	}
	base, err := url.Parse(config.Host)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.RawPath != "" || base.Path != "" && base.Path != "/" {
		return nil, errors.New("invalid cluster access gateway origin")
	}
	config = rest.CopyConfig(config)
	base.Path = "/gateway/v1/clusters/" + cluster
	config.Host = base.String()
	config.ContentType = "application/json"
	config.AcceptContentTypes = "application/json"
	return config, nil
}

func (dispatcher ClusterDispatcher) dispatchKubectlRead(ctx context.Context, request DispatchRequest) (Outcome, error) {
	read, err := decodeKubectlRead(request.Claim.ExecutionSpec)
	if err != nil {
		return Outcome{FailureStage: "decode"}, err
	}
	config, err := dispatcher.kubectlReadGatewayConfig(ctx, request, read.target.ClusterID)
	if err != nil {
		return Outcome{FailureStage: "gateway_config"}, err
	}
	analysis := cmdplan.Analyze(read.command)
	if len(analysis.Calls) == 1 && analysis.Calls[0].Verb == "describe" {
		return dispatchBoundedDescribe(ctx, config, read)
	}
	runner := executor.NewRunner(executor.Options{
		ShellEnabled: false, // Web controlled reads never fall back to a local shell.
		TargetID:     read.target.ClusterID,
		TargetBound:  true,
		RESTConfig:   config,
		KubectlBin:   dispatcher.KubectlBin,
		RequestCheck: frozenRequestCheck(read.set),
		MaxBytes:     dispatcher.MaxBytes,
	})
	prepared, err := runner.PrepareKubectl(ctx, read.command)
	if err != nil {
		return Outcome{FailureStage: "prepare"}, err
	}
	authorized, err := runner.AuthorizeKubectl(prepared, read.command)
	if err != nil {
		return Outcome{FailureStage: "authorize"}, err
	}
	result, err := runner.RunKubectl(authorized, read.command)
	if err != nil {
		return Outcome{FailureStage: "run"}, err
	}
	code := result.ExitCode
	outcome := Outcome{Confirmed: true, ExitCode: &code, Goal: GoalMet, Stdout: result.Stdout, Stderr: result.Stderr, OutputTruncated: result.Truncated}
	if code != 0 {
		outcome.Goal = GoalNotMet
		outcome.OutputNote = "kubectl 非零退出，按失败留痕"
	}
	return outcome, nil
}

// frozenRequestCheck 是 Worker 侧的防御性复核：每个实际转发请求都必须命中
// 已冻结请求集。权威授权仍由 Gateway 逐请求向 API 复核。
func frozenRequestCheck(set requestset.Set) func(*http.Request) error {
	return func(request *http.Request) error {
		if request == nil || request.URL == nil {
			return errors.New("TARGET_ACCESS_DENIED: invalid target request")
		}
		facts, err := requestset.Facts(request.Method, request.URL.RequestURI())
		if err != nil {
			return fmt.Errorf("TARGET_ACCESS_DENIED: %w", err)
		}
		if set.Find(facts) == nil {
			return errors.New("TARGET_ACCESS_DENIED: request is outside the frozen request set")
		}
		return nil
	}
}

// readSetTransport 在既有派发头上追加请求集版本，选择 Gateway 的解析模式。
// API 仍按租约约束核对，模式头不能扩大权限。
type readSetTransport struct {
	next   http.RoundTripper
	permit store.ExecutionPermit
}

func (transport readSetTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	permit := transport.permit
	request.Header.Set("X-AegisOps-Lease-ID", permit.TargetLeaseRef)
	request.Header.Set("X-AegisOps-Execution-ID", permit.ExecutionID)
	request.Header.Set("X-AegisOps-Spec-Digest", permit.SpecDigest)
	request.Header.Set("X-AegisOps-Claim-Generation", fmt.Sprintf("%d", permit.ClaimGeneration))
	request.Header.Set("X-AegisOps-Permit-ID", permit.PermitID)
	request.Header.Set("X-AegisOps-Dispatch-ID", permit.DispatchID)
	request.Header.Set("X-AegisOps-Request-Set-Version", fmt.Sprintf("%d", requestset.Version))
	return transport.next.RoundTrip(request)
}
