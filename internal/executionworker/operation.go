package executionworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	"k8s.io/client-go/rest"
)

func operationName(tool, version string) bool {
	return tool == operationplan.PrepareTool && version == "1" || tool == "kubectl" && version == operationplan.Version || (tool == "create_validate" || tool == "create_resource") && version == "1"
}

func DecodeOperation(spec store.ExecutionSpec) (operationplan.Target, error) {
	var target operationplan.Target
	if !operationName(spec.ToolName, spec.ToolVersion) || spec.ExecutorType != "cluster_tool" || spec.Arguments != "{}" || !decodeObject(spec.Target, &target) || target.ClusterID == "" || len(target.Allowed) == 0 || target.Prepare != (spec.ToolName == operationplan.PrepareTool || spec.ToolName == "create_validate") {
		return target, errUnsupportedClusterSpec
	}
	if target.Create == nil {
		program, err := cmdplan.ControlledProgram(target.Command)
		if err != nil || cmdplan.RenderProgram(program) != target.Command {
			return target, errUnsupportedClusterSpec
		}
	} else {
		if target.Command != "create_resource" || (spec.ToolName != "create_validate" && spec.ToolName != "create_resource") {
			return target, errUnsupportedClusterSpec
		}
		if _, _, err := target.Create.Parse(target.Namespace); err != nil {
			return target, errUnsupportedClusterSpec
		}
	}
	if !target.Prepare && (len(target.Requests) == 0 || len(target.Requests) > operationplan.MaxRequests || target.Source == "") {
		return target, errUnsupportedClusterSpec
	}
	for _, request := range target.Requests {
		if request.Method == "GET" || len(request.Body) > 256<<10 {
			return target, errUnsupportedClusterSpec
		}
		if _, err := target.Check(request.Method, request.URI); err != nil {
			return target, errUnsupportedClusterSpec
		}
	}
	return target, nil
}

func authorizeOperation(ctx context.Context, auth ClusterAuthorizer, actor string, target operationplan.Target) error {
	if target.Prepare {
		for _, allowed := range target.Allowed {
			if len(allowed.Actions) > 0 && allowed.Actions[0] == authz.ActionRead {
				return auth.Authorize(ctx, actor, allowed)
			}
		}
		return errors.New("operation read authority unavailable")
	}
	for _, request := range target.Requests {
		facts, err := target.Check(request.Method, request.URI)
		if err != nil {
			return err
		}
		if err := auth.Authorize(ctx, actor, target.AuthorizationTarget(facts)); err != nil {
			return err
		}
	}
	return nil
}

func (r ClusterLeaseResolver) resolveOperation(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	target, err := DecodeOperation(claim.ExecutionSpec)
	if err != nil {
		return "", err
	}
	version, err := r.Credentials.ExecutionVersion(ctx, target.ClusterID)
	if err != nil || version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if err := authorizeOperation(ctx, r.Authorizer, claim.ActorID, target); err != nil {
		return "", err
	}
	return r.createLease(ctx, claim, target.ClusterID, ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: version, Operation: &target})
}

type operationCapture struct {
	mu       sync.Mutex
	requests []model.OperationRequest
	failed   bool
	count    int
}
type operationTransport struct {
	next    http.RoundTripper
	permit  store.ExecutionPermit
	target  operationplan.Target
	capture *operationCapture
}

func (t operationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	uri := strings.TrimPrefix(r.URL.RequestURI(), "/gateway/v1/clusters/"+t.target.ClusterID)
	if _, err := t.target.Check(r.Method, uri); err != nil {
		return nil, err
	}
	clone := r.Clone(r.Context())
	clone.Header = r.Header.Clone()
	clone.Header.Set("X-AegisOps-Operation", "1")
	var planned model.OperationRequest
	if r.Method != "GET" {
		var body []byte
		var err error
		if r.Body != nil {
			body, err = io.ReadAll(io.LimitReader(r.Body, (256<<10)+1))
			r.Body.Close()
		}
		if err != nil || len(body) > 256<<10 {
			return nil, errors.New("operation body budget exceeded")
		}
		planned = model.OperationRequest{Method: r.Method, URI: uri, ContentType: r.Header.Get("Content-Type"), Body: string(body)}
		if t.target.Create != nil {
			u, _ := url.ParseRequestURI(planned.URI)
			q := u.Query()
			q.Del("dryRun")
			u.RawQuery = q.Encode()
			planned.URI = u.RequestURI()
		}
		clone.Body = io.NopCloser(bytes.NewReader(body))
		clone.GetBody = nil
		clone.ContentLength = int64(len(body))
	}
	if t.capture != nil {
		t.capture.mu.Lock()
		t.capture.count++
		count := t.capture.count
		t.capture.mu.Unlock()
		if count > 256 {
			return nil, errors.New("operation request budget exceeded")
		}
	}
	response, err := (execDispatchTransport{next: t.next, permit: t.permit}).RoundTrip(clone)
	if t.capture != nil && planned.Method != "" {
		t.capture.mu.Lock()
		defer t.capture.mu.Unlock()
		if err != nil || response.StatusCode < 200 || response.StatusCode >= 300 {
			t.capture.failed = true
		} else {
			t.capture.requests = append(t.capture.requests, planned)
		}
	}
	return response, err
}

func (d ClusterDispatcher) dispatchOperation(ctx context.Context, request DispatchRequest) (Outcome, error) {
	target, err := DecodeOperation(request.Claim.ExecutionSpec)
	if err != nil {
		return Outcome{}, err
	}
	config, err := d.clusterReadGatewayConfig(ctx, target.ClusterID)
	if err != nil {
		return Outcome{}, err
	}
	config.Timeout = 20 * time.Second
	capture := &operationCapture{}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return operationTransport{next: next, permit: request.Permit, target: target, capture: capture}
	})
	var result tools.ToolResult
	code := 0
	if target.Prepare && target.Create != nil {
		runner := executor.NewRunner(executor.Options{ShellEnabled: false, CreateOnly: true, DeferSecretMaterialization: true, TargetBound: true, TargetID: target.ClusterID, RESTConfig: config, Namespace: target.Namespace, RequestCheck: func(r *http.Request) error { _, err := target.Check(r.Method, r.URL.RequestURI()); return err }})
		tool := tools.NewCreateTool(tools.CreateOptions{Policy: target.Create.Policy, Limits: target.Create.Limits, DefaultNamespace: target.Namespace, SecretAccess: target.Create.SecretAccess}, runner, nil, request.Claim.SessionID)
		raw, _ := json.Marshal(map[string]any{"mode": "dry_run", "manifest": target.Create.Manifest})
		result, err = tool.Execute(ctx, raw)
		if err != nil {
			return Outcome{}, err
		}
		if !tools.Present(result).Ok || capture.failed || len(capture.requests) == 0 {
			code = 1
		} else {
			data := result.Data.(map[string]any)
			data["requests"] = capture.requests
			data["proposalId"] = request.Claim.ExecutionID
			data["proposal_id"] = request.Claim.ExecutionID
		}
	} else if target.Prepare {
		runner := executor.NewRunner(executor.Options{ShellEnabled: false, TargetBound: true, TargetID: target.ClusterID, Namespace: target.Namespace, RESTConfig: config, KubectlBin: d.KubectlBin, MaxBytes: 65536, RequestCheck: func(r *http.Request) error { _, err := target.Check(r.Method, r.URL.RequestURI()); return err }})
		prepared, err := runner.PrepareKubectl(ctx, target.Command)
		if err != nil {
			return Outcome{}, err
		}
		authorized, err := runner.AuthorizeKubectl(prepared, target.Command)
		if err != nil {
			return Outcome{}, err
		}
		observed, err := runner.RunKubectl(authorized, target.Command)
		if err != nil {
			return Outcome{}, err
		}
		if observed.ExitCode != 0 || capture.failed || len(capture.requests) == 0 || len(capture.requests) > operationplan.MaxRequests {
			code = 1
			result = tools.ResultErrorWithCode(tools.ErrorPolicyDenied, "变更预演未取得完整且可确认的请求计划，未提交审批")
		} else {
			result = tools.ToolResult{Data: map[string]any{"requests": capture.requests, "command": target.Command}, Text: "变更已完成服务端预演，尚未实际提交"}
		}
	} else {
		if target.Create != nil {
			keys, err := target.AskInputs()
			if err != nil {
				return Outcome{}, err
			}
			if len(keys) > 0 {
				if err := waitCreateInput(ctx, config); err != nil {
					return Outcome{}, err
				}
			}
		}
		observed, err := executor.ExecuteOperationRequests(ctx, config, target.Requests)
		if err != nil {
			safe := tools.ToolResult{Data: observed, Text: "执行结果未知，保留已收到的逐请求回执，禁止重发", ErrorCode: tools.ErrorSubmissionUnknown}
			return Outcome{ResourceResult: &safe, Goal: NotVerified}, err
		}
		if target.Create != nil && target.Create.Verify && observed.ExitCode == 0 {
			runner := executor.NewRunner(executor.Options{ShellEnabled: false, TargetBound: true, TargetID: target.ClusterID, RESTConfig: config, Namespace: target.Namespace, RequestCheck: func(r *http.Request) error { _, err := target.Check(r.Method, r.URL.RequestURI()); return err }})
			for i := range observed.CreatedObjects {
				object := &observed.CreatedObjects[i]
				if object.Kind == "Secret" {
					object.Verify = &executor.VerifyResult{APIVersion: object.APIVersion, Kind: object.Kind, Namespace: object.Namespace, Name: object.Name, Ready: object.UID != "", Reason: "创建响应已确认对象；未读取 Secret 值"}
					continue
				}
				v, err := runner.Verify(ctx, executor.VerifyRequest{Ref: executor.ObjectRef{APIVersion: object.APIVersion, Kind: object.Kind, Namespace: object.Namespace, Name: object.Name, UID: object.UID}, ExpectedGeneration: object.Generation, Timeout: time.Duration(target.Create.TimeoutSeconds) * time.Second})
				if err != nil {
					v = executor.VerifyResult{Kind: object.Kind, Namespace: object.Namespace, Name: object.Name, Reason: "提交后回读未完成，需继续核对"}
				}
				object.Verify = &v
			}
		}
		code = observed.ExitCode
		result = tools.ToolResult{Data: observed, Text: "变更已取得提交与回读回执，业务恢复效果需按证据验证"}
		if code != 0 {
			result.ErrorCode = tools.ErrorToolFailed
		}
	}
	raw, _ := json.Marshal(result)
	if len(raw) > 256<<10 {
		return Outcome{}, errors.New("operation result budget exceeded")
	}
	var safe tools.ToolResult
	if json.Unmarshal([]byte(store.RedactJSONPayload(string(raw))), &safe) != nil {
		return Outcome{}, errors.New("unsafe operation result")
	}
	goal := GoalMet
	if code != 0 {
		goal = GoalNotMet
	}
	return Outcome{Confirmed: true, ExitCode: &code, Goal: goal, ResourceResult: &safe}, nil
}

func waitCreateInput(ctx context.Context, config *rest.Config) error {
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for {
		r, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(config.Host, "/")+"/_create_input", nil)
		if err != nil {
			return err
		}
		response, err := client.Do(r)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		response.Body.Close()
		if response.StatusCode == 204 {
			return nil
		}
		if response.StatusCode != 425 {
			return errors.New("creation input denied or unavailable")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
