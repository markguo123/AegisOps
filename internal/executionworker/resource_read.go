package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	reader "github.com/k8s-ai/k8s-ai/internal/kubernetes"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type ResourceReadTarget struct {
	ClusterID string                 `json:"clusterId"`
	Tool      string                 `json:"tool"`
	Query     ktools.RemoteReadQuery `json:"query"`
}

const PodLogObserveTool = "pod_log_observe"

func DecodeResourceRead(spec store.ExecutionSpec) (ResourceReadTarget, error) {
	var target ResourceReadTarget
	if !isResourceRead(spec.ToolName) || spec.ToolVersion != "1" || spec.ExecutorType != "cluster_tool" || spec.Arguments != "{}" || !decodeObject(spec.Target, &target) || target.ClusterID == "" || target.Tool != spec.ToolName {
		return target, errUnsupportedClusterSpec
	}
	name := target.Tool
	if name == PodLogObserveTool {
		name = "get_resource"
		if target.Query.Kind != "Pod" {
			return target, errUnsupportedClusterSpec
		}
	}
	q, err := target.Query.Normalize(name, "")
	if err != nil || q != target.Query || target.Tool == "get_logs" && q.UID == "" {
		return target, errUnsupportedClusterSpec
	}
	return target, nil
}

func authorizeResourceRead(ctx context.Context, auth ClusterAuthorizer, actor string, target ResourceReadTarget) error {
	if auth == nil {
		return errors.New("authorization unavailable")
	}
	name := target.Tool
	if name == PodLogObserveTool {
		name = "get_logs"
	}
	if err := auth.Authorize(ctx, actor, target.Query.Target(name, target.ClusterID)); err != nil {
		return err
	}
	if name == "get_logs" {
		t := target.Query.Target(target.Tool, target.ClusterID)
		t.Subresource = ""
		t.Actions = []string{authz.ActionRead}
		return auth.Authorize(ctx, actor, t)
	}
	return nil
}

func (r ClusterLeaseResolver) resolveResourceRead(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	target, err := DecodeResourceRead(claim.ExecutionSpec)
	if err != nil {
		return "", err
	}
	version, err := r.Credentials.ExecutionVersion(ctx, target.ClusterID)
	if err != nil || version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if err := authorizeResourceRead(ctx, r.Authorizer, claim.ActorID, target); err != nil {
		return "", err
	}
	return r.createLease(ctx, claim, target.ClusterID, ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: version, StructuredRead: &target})
}

type resourceReadTransport struct {
	next   http.RoundTripper
	permit store.ExecutionPermit
	target ResourceReadTarget
}

func (t resourceReadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	prefix := "/gateway/v1/clusters/" + t.target.ClusterID
	uri := strings.TrimPrefix(r.URL.RequestURI(), prefix)
	if r.Method != "GET" || uri != t.target.Query.URI(t.target.Tool) || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.Header.Get("Upgrade") != "" {
		return nil, errors.New("request exceeds frozen resource read")
	}
	clone := r.Clone(r.Context())
	clone.Header = r.Header.Clone()
	clone.Header.Set("X-AegisOps-Structured-Read", "1")
	return (execDispatchTransport{next: t.next, permit: t.permit}).RoundTrip(clone)
}

func (d ClusterDispatcher) dispatchResourceRead(ctx context.Context, request DispatchRequest) (Outcome, error) {
	target, err := DecodeResourceRead(request.Claim.ExecutionSpec)
	if err != nil {
		return Outcome{}, err
	}
	// Reuse the existing mTLS Gateway origin validation and path construction.
	config, err := d.clusterReadGatewayConfig(ctx, target.ClusterID)
	if err != nil {
		return Outcome{}, err
	}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return resourceReadTransport{next: next, permit: request.Permit, target: target}
	})
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return Outcome{}, err
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cs, err := clientset.NewForConfigAndClient(config, httpClient)
	if err != nil {
		return Outcome{}, err
	}
	name := target.Tool
	if name == PodLogObserveTool {
		name = "get_resource"
	}
	source := reader.NewClientWithClientset(cs)
	var result tools.ToolResult
	var next string
	if target.Tool == PodLogObserveTool {
		pod, readErr := source.GetPod(ctx, target.Query.Namespace, target.Query.Name)
		if readErr != nil {
			result = tools.ExecutionError(readErr)
		} else {
			data := model.SummarizePod(pod)
			names := make([]string, 0, len(pod.Spec.Containers))
			for _, c := range pod.Spec.Containers {
				names = append(names, c.Name)
			}
			data["containerNames"] = names
			initNames := make([]string, 0, len(pod.Spec.InitContainers))
			for _, c := range pod.Spec.InitContainers {
				initNames = append(initNames, c.Name)
			}
			data["initContainerNames"] = initNames
			result = tools.ToolResult{Data: data, Text: "Pod 日志身份已观测"}
		}
	} else {
		result, next, err = ktools.ExecuteRemoteRead(ctx, source, name, target.Query)
	}
	if err != nil {
		return Outcome{}, err
	}
	if data, err := json.Marshal(result.Data); err != nil || len(data) > 256<<10 {
		result = tools.ResultErrorWithCode("OUTPUT_LIMIT", "资源摘要超过输出预算；请缩小 limit 或查询范围。")
		next = ""
	}
	safe, _ := json.Marshal(struct {
		Data      any    `json:"data,omitempty"`
		Text      string `json:"text"`
		ErrorCode string `json:"errorCode,omitempty"`
		Truncated bool   `json:"truncated,omitempty"`
	}{result.Data, result.Text, result.ErrorCode, result.Truncated})
	// Apply normal egress redaction before persistence. ModelOnly is never copied.
	safe = []byte(store.RedactJSONPayload(string(safe)))
	var clean tools.ToolResult
	var wire struct {
		Data      any    `json:"data"`
		Text      string `json:"text"`
		ErrorCode string `json:"errorCode"`
		Truncated bool   `json:"truncated"`
	}
	if json.Unmarshal(safe, &wire) != nil {
		return Outcome{}, errors.New("invalid safe read result")
	}
	clean = tools.ToolResult{Data: wire.Data, Text: wire.Text, ErrorCode: wire.ErrorCode, Truncated: wire.Truncated}
	if clean.ErrorCode == "" {
		presentation := tools.Present(clean)
		if !presentation.Ok {
			clean.ErrorCode = presentation.ErrorCode
		}
	}
	code := 0
	if clean.ErrorCode != "" {
		code = 1
	}
	if data, ok := clean.Data.(map[string]any); ok && data["error"] != nil {
		code = 1
	}
	observation := ""
	if target.Tool == "list_resources" || target.Tool == PodLogObserveTool {
		observation = store.GatewayObservationID(request.Claim.ExecutionID, request.Claim.Fence.Generation, store.ExecutionFieldDigest("structured-read\x00"+request.Claim.SpecDigest))
	}
	return Outcome{Confirmed: true, Goal: GoalMet, ExitCode: &code, ResourceResult: &clean, NextPageToken: next, ObservationID: observation}, nil
}

func isResourceRead(name string) bool {
	return ktools.RemoteReadName(name) || name == PodLogObserveTool
}
