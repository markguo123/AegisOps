package executionworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/kubernetes"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

func DecodeScanRead(spec store.ExecutionSpec) (scanread.Target, error) {
	var target scanread.Target
	if !scanread.Name(spec.ToolName) || spec.ToolVersion != "1" || spec.ExecutorType != "cluster_tool" || spec.Arguments != "{}" || !decodeObject(spec.Target, &target) || target.ClusterID == "" || target.ScanRunID != spec.ExecutionID || target.Tool != spec.ToolName || len(target.Allowed) == 0 {
		return target, errUnsupportedClusterSpec
	}
	q, err := target.Query.Normalize(target.Tool, "")
	if err != nil || q != target.Query {
		return target, errUnsupportedClusterSpec
	}
	for i, key := range target.Allowed {
		if slices.Contains(target.Allowed[:i], key) {
			return target, errUnsupportedClusterSpec
		}
		found := key == "/pods/log"
		for _, r := range scanread.Resources {
			if key == r.Key() {
				found = true
				break
			}
		}
		if !found {
			return target, errUnsupportedClusterSpec
		}
	}
	return target, nil
}

func (r ClusterLeaseResolver) resolveScanRead(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	target, err := DecodeScanRead(claim.ExecutionSpec)
	if err != nil {
		return "", err
	}
	version, err := r.Credentials.ExecutionVersion(ctx, target.ClusterID)
	if err != nil || version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if err := r.Authorizer.Authorize(ctx, claim.ActorID, target.Query.Primary(target.Tool, target.ClusterID)); err != nil {
		return "", err
	}
	return r.createLease(ctx, claim, target.ClusterID, ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: version, ScanRead: &target})
}

// EqualScanRead compares only the frozen public protocol representation.
func EqualScanRead(a, b scanread.Target) bool { return reflect.DeepEqual(a, b) }

type scanReadTransport struct {
	next   http.RoundTripper
	permit store.ExecutionPermit
	target scanread.Target
	count  *atomic.Uint64
	pods   *scanPodUIDs
}

type scanPodUIDs struct {
	mu     sync.Mutex
	values map[string]string
}

func (p *scanPodUIDs) remember(raw []byte) {
	var object struct {
		Kind     string
		Metadata struct{ Namespace, Name, UID string }
		Items    []json.RawMessage
	}
	if json.Unmarshal(raw, &object) != nil {
		return
	}
	if object.Kind == "PodList" {
		for _, item := range object.Items {
			var pod map[string]json.RawMessage
			if json.Unmarshal(item, &pod) == nil {
				pod["kind"] = json.RawMessage(`"Pod"`)
				raw, _ := json.Marshal(pod)
				p.remember(raw)
			}
		}
		return
	}
	if object.Kind != "Pod" || object.Metadata.UID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.values[object.Metadata.Namespace+"/"+object.Metadata.Name] = object.Metadata.UID
}

func (t scanReadTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasSuffix(request.URL.Path, "/log") {
		copy := request.Clone(request.Context())
		u := *request.URL
		copy.URL = &u
		query := u.Query()
		query.Set("limitBytes", "65536")
		copy.URL.RawQuery = query.Encode()
		request = copy
	}
	uri := strings.TrimPrefix(request.URL.RequestURI(), "/gateway/v1/clusters/"+t.target.ClusterID)
	target, _, err := t.target.RequestTarget(request.Method, uri)
	if err != nil {
		return nil, err
	}
	if request.ContentLength != 0 || len(request.TransferEncoding) != 0 || request.Header.Get("Upgrade") != "" {
		return nil, errors.New("invalid scan request framing")
	}
	clone := request.Clone(request.Context())
	copyURL := *request.URL
	clone.URL = &copyURL
	clone.Header = request.Header.Clone()
	clone.Header.Set("X-AegisOps-Scan-Read", "1")
	if target.Subresource == "log" {
		t.pods.mu.Lock()
		uid := t.pods.values[target.Namespace+"/"+target.Name]
		t.pods.mu.Unlock()
		if uid == "" {
			return nil, errors.New("scan log Pod UID unavailable")
		}
		clone.Header.Set("X-AegisOps-Scan-Pod-UID", uid)
		response, err := t.forward(clone)
		if err != nil || response.StatusCode < 200 || response.StatusCode >= 300 {
			return response, err
		}
		raw, err := io.ReadAll(io.LimitReader(response.Body, 65537))
		response.Body.Close()
		if err != nil || len(raw) > 65536 {
			return nil, errors.New("scan log response exceeds byte budget")
		}
		response.Body = io.NopCloser(bytes.NewReader(raw))
		response.ContentLength = int64(len(raw))
		response.Header.Del("Content-Length")
		return response, nil
	}
	list := target.Name == "" && !strings.HasSuffix(clone.URL.Path, "/version")
	if list {
		q := clone.URL.Query()
		q.Set("limit", "200")
		clone.URL.RawQuery = q.Encode()
	}
	var items []json.RawMessage
	var first map[string]json.RawMessage
	var response *http.Response
	total := 0
	for page := 0; page < 50; page++ {
		response, err = t.forward(clone)
		if err != nil {
			return nil, err
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return response, nil
		}
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
		response.Body.Close()
		total += len(raw)
		if readErr != nil || total > 8<<20 {
			return nil, errors.New("scan response budget exceeded")
		}
		t.pods.remember(raw)
		if !list {
			response.Body = io.NopCloser(bytes.NewReader(raw))
			response.ContentLength = int64(len(raw))
			return response, nil
		}
		var object map[string]json.RawMessage
		var batch struct {
			Items    []json.RawMessage
			Metadata struct {
				Continue string `json:"continue"`
			}
		}
		if json.Unmarshal(raw, &object) != nil || json.Unmarshal(raw, &batch) != nil || object["items"] == nil {
			return nil, errors.New("invalid scan list response")
		}
		if first == nil {
			first = object
		}
		items = append(items, batch.Items...)
		if batch.Metadata.Continue == "" {
			first["items"], _ = json.Marshal(items)
			first["metadata"] = json.RawMessage(`{}`)
			merged, _ := json.Marshal(first)
			response.Body = io.NopCloser(bytes.NewReader(merged))
			response.ContentLength = int64(len(merged))
			response.Header.Del("Content-Length")
			return response, nil
		}
		q := clone.URL.Query()
		q.Set("continue", batch.Metadata.Continue)
		clone.URL.RawQuery = q.Encode()
	}
	return nil, errors.New("scan page budget exhausted")
}

func (t scanReadTransport) forward(request *http.Request) (*http.Response, error) {
	uri := strings.TrimPrefix(request.URL.RequestURI(), "/gateway/v1/clusters/"+t.target.ClusterID)
	if _, _, err := t.target.RequestTarget(request.Method, uri); err != nil {
		return nil, err
	}
	if t.count.Add(1) > scanread.MaxRequests {
		return nil, errors.New("scan request budget exhausted")
	}
	return (execDispatchTransport{next: t.next, permit: t.permit}).RoundTrip(request)
}

func (d ClusterDispatcher) dispatchScanRead(ctx context.Context, request DispatchRequest) (Outcome, error) {
	target, err := DecodeScanRead(request.Claim.ExecutionSpec)
	if err != nil {
		return Outcome{}, err
	}
	config, err := d.clusterReadGatewayConfig(ctx, target.ClusterID)
	if err != nil {
		return Outcome{}, err
	}
	var count atomic.Uint64
	pods := &scanPodUIDs{values: map[string]string{}}
	config.Timeout = 15 * time.Second
	config.ContentType = "application/json"
	config.AcceptContentTypes = "application/json"
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return scanReadTransport{next: next, permit: request.Permit, target: target, count: &count, pods: pods}
	})
	client, err := kubernetes.NewClientForConfig(config)
	if err != nil {
		return Outcome{}, err
	}
	var result tools.ToolResult
	if target.Tool == "node_metrics" {
		result, err = ktools.ReadNodeUsage(ctx, client, client, target.Query.Name)
	} else {
		opts := model.ScanOptions{Namespace: target.Query.Namespace, Timeout: 90 * time.Second, RequestTimeout: 15 * time.Second, Concurrency: 4, Phase2Concurrency: 2, CollectEvents: true, CollectLogs: true, MaxLogLines: 100, MaxLogBytes: 65536, MaxLogLineBytes: 4096, PodLogsTimeout: 10 * time.Second, ReportMode: "none", ScanRequestCount: count.Load}
		opts.Attribution.ClusterID = target.ClusterID
		opts.PreviousScan = target.History
		if target.Query.Kind == "Pod" {
			opts.DiagnosticTarget = &model.ResourceRef{Kind: "Pod", Namespace: target.Query.Namespace, Name: target.Query.Name}
		}
		for _, tool := range tools.NewDiagnosisTools(service.NewForClient(client), opts, map[string]bool{}) {
			if tool.Name() == target.Tool {
				raw, _ := json.Marshal(target.Query)
				result, err = tool.Execute(ctx, raw)
				break
			}
		}
	}
	if err != nil {
		return Outcome{}, err
	}
	if result.Data == nil && result.ErrorCode == "" {
		result = tools.ResultError("诊断未返回可确认结果")
	}
	if data, ok := result.Data.(map[string]any); ok {
		data["gatewayReadRequests"] = count.Load()
		data["requestBudget"] = scanread.MaxRequests
	}
	safe, err := safeScanResult(result)
	if err != nil {
		return Outcome{}, err
	}
	code := 0
	goal := GoalMet
	if !tools.Present(safe).Ok {
		code = 1
		goal = GoalNotMet
	}
	return Outcome{Confirmed: true, Goal: goal, ExitCode: &code, ResourceResult: &safe}, nil
}

func safeScanResult(result tools.ToolResult) (tools.ToolResult, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if len(raw) > 256<<10 {
		result = tools.ResultErrorWithCode("OUTPUT_LIMIT", "诊断结果超过输出预算，请缩小命名空间或对象范围。")
		raw, _ = json.Marshal(result)
	}
	var safe tools.ToolResult
	if json.Unmarshal([]byte(store.RedactJSONPayload(string(raw))), &safe) != nil {
		return tools.ToolResult{}, errors.New("invalid scan result")
	}
	return safe, nil
}
