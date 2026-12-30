package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

type remoteResourceTool struct {
	engine          *GeneralEngine
	run             controlclient.RunClaim
	name, namespace string
	kinds           []string
	disabled        func(string) bool
	pod             podReadTool
}

func registerRemoteResourceTools(reg *tools.Registry, e *GeneralEngine, run controlclient.RunClaim, namespace string, discovery []string, disabled func(string) bool) error {
	pod := podReadTool{engine: e, run: run, namespace: namespace, discoveryNamespaces: discovery, allowCandidates: !disabled("list_resources") && !disabled("get_pods"), allowEvents: !disabled("get_events")}
	for _, name := range []string{"get_resource", "list_resources", "get_logs"} {
		if disabled(name) {
			continue
		}
		kinds := ktools.RemoteReadKinds(name == "list_resources", disabled)
		if name != "get_logs" && len(kinds) == 0 {
			continue
		}
		remote := remoteResourceTool{engine: e, run: run, name: name, namespace: namespace, kinds: kinds, disabled: disabled, pod: pod}
		var tool tools.Tool = remote
		if err := reg.Register(tool); err != nil {
			return err
		}
	}
	return nil
}
func (t remoteResourceTool) Name() string { return t.name }
func (t remoteResourceTool) Description() string {
	switch t.name {
	case "get_resource":
		return "读取已知资源的安全状态摘要；Pod 支持候选发现与 UID 关联事件，存储对象分别授权关联读取。"
	case "list_resources":
		return "读取有限资源页；使用同一查询和返回的 continue 读取下一页。未查全时不能断言资源不存在。支持 Pod ownerKind/ownerUID 和 EndpointSlice service 过滤。"
	default:
		return "读取精确 Pod 容器 current 或 previous 日志，分别校验 logs 权限，绑定 Pod UID；返回采样时间、截断与缺证。"
	}
}
func (t remoteResourceTool) IsReadOnly(json.RawMessage) bool      { return true }
func (t remoteResourceTool) Risk(json.RawMessage) model.RiskLevel { return model.RiskSafe }
func (t remoteResourceTool) OperationFacts(raw json.RawMessage) (tools.OperationFacts, error) {
	var q ktools.RemoteReadQuery
	if t.name == "get_logs" {
		args, err := tools.ParseArgs(raw, "namespace", "pod", "instance")
		if err != nil {
			return tools.OperationFacts{}, err
		}
		q = ktools.RemoteReadQuery{Kind: "Pod", Namespace: args["namespace"], Name: args["pod"], Instance: args["instance"]}
	} else {
		if err := decodeObjectArguments(raw, &q); err != nil {
			return tools.OperationFacts{}, err
		}
	}
	q, err := q.Normalize(t.name, t.namespace)
	if err != nil {
		return tools.OperationFacts{}, err
	}
	return tools.OperationFacts{Targets: []authz.Target{q.Target(t.name, "")}}, nil
}
func (t remoteResourceTool) ScopedInputSchema(scope tools.AccessScope) (any, bool) {
	if t.name == "get_logs" {
		if !scope.Advertises(tools.Capability{Domain: "kubernetes", Resource: "/pods", Action: "logs"}) {
			return nil, false
		}
		return t.InputSchema(), true
	}
	copy := t
	copy.kinds = nil
	for _, kind := range t.kinds {
		target := (ktools.RemoteReadQuery{Kind: kind}).Target(t.name, "")
		if scope.Advertises(tools.Capability{Domain: "kubernetes", Resource: target.Resource, Action: "read"}) {
			copy.kinds = append(copy.kinds, kind)
		}
	}
	if len(copy.kinds) == 0 {
		return nil, false
	}
	return copy.InputSchema(), true
}
func (t remoteResourceTool) InputSchema() any {
	properties := map[string]any{"namespace": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string", "enum": t.kinds}}
	properties["includeUsage"] = map[string]any{"type": "boolean", "description": "仅 Node 可选读取 CPU/内存用量；指标缺失时保留资源状态并披露缺证"}
	required := []string{"kind"}
	if t.name == "list_resources" {
		for _, name := range []string{"labelSelector", "fieldSelector", "continue", "service", "ownerKind", "ownerUID"} {
			properties[name] = map[string]any{"type": "string"}
		}
		properties["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "default": 50}
	} else if t.name == "get_resource" {
		properties["name"] = map[string]any{"type": "string"}
		required = append(required, "name")
	} else {
		delete(properties, "kind")
		delete(properties, "includeUsage")
		properties["pod"] = map[string]any{"type": "string"}
		properties["container"] = map[string]any{"type": "string"}
		instances := []string{"current"}
		if !t.disabled("get_previous_logs") {
			instances = append(instances, "previous")
		}
		properties["instance"] = map[string]any{"type": "string", "enum": instances}
		properties["tailLines"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 5000}
		properties["sinceSeconds"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 604800}
		required = []string{"namespace", "pod", "instance"}
	}
	return map[string]any{"type": "object", "additionalProperties": false, "properties": properties, "required": required}
}
func (t remoteResourceTool) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var q ktools.RemoteReadQuery
	if t.name == "get_logs" {
		var args struct {
			Namespace    string `json:"namespace"`
			Pod          string `json:"pod"`
			Container    string `json:"container"`
			Instance     string `json:"instance"`
			TailLines    int64  `json:"tailLines"`
			SinceSeconds int64  `json:"sinceSeconds"`
		}
		if decodeObjectArguments(raw, &args) != nil {
			return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "日志参数无效。"), nil
		}
		q = ktools.RemoteReadQuery{Kind: "Pod", Namespace: args.Namespace, Name: args.Pod, Container: args.Container, Instance: args.Instance, TailLines: args.TailLines, SinceSeconds: args.SinceSeconds}
	} else {
		if decodeObjectArguments(raw, &q) != nil {
			return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "资源参数无效。"), nil
		}
	}
	if q.PageToken != "" || q.UID != "" || q.ObservationID != "" || q.ExpiresAt != 0 || q.Page != 0 {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "不接受内部观测参数。"), nil
	}
	if t.name == "get_resource" && q.Kind == "Pod" && q.Namespace == "" && t.namespace == "" {
		if !slices.Contains(t.kinds, "Pod") || q.Disabled(t.name, t.disabled) {
			return tools.ResultErrorWithCode(tools.ErrorUnsupported, "Pod 查询当前不可用。"), nil
		}
		// Validate all non-target fields before invoking the existing discovery path.
		check := q
		check.Namespace = "validation"
		if _, err := check.Normalize(t.name, ""); err != nil {
			return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, err.Error()), nil
		}
		target, _ := json.Marshal(namedTarget{Name: q.Name})
		return t.pod.Execute(ctx, target)
	}
	var err error
	q, err = q.Normalize(t.name, t.namespace)
	if err != nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, err.Error()), nil
	}
	if t.name != "get_logs" && !slices.Contains(t.kinds, q.Kind) || q.Disabled(t.name, t.disabled) {
		return tools.ResultErrorWithCode(tools.ErrorUnsupported, "该读取能力当前不可用，未执行。"), nil
	}
	includeUsage := q.IncludeUsage
	q.IncludeUsage = false
	if t.name == "get_resource" && q.Kind == "Pod" {
		target, _ := json.Marshal(namedTarget{Namespace: q.Namespace, Name: q.Name})
		return t.pod.Execute(ctx, target)
	}
	if t.name == "get_logs" {
		call, err := t.engine.beginToolCall(ctx, "log-pod", 0, q.Namespace+"/"+q.Name)
		if err != nil {
			return tools.ToolResult{}, err
		}
		observed, err := t.engine.API.ProposeResourceRead(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, "get_logs", q)
		if err != nil {
			return resourceReadFailure(err)
		}
		view, err := t.engine.waitExecution(ctx, t.run, observed)
		if err != nil {
			return tools.ToolResult{}, err
		}
		if view.Status != "succeeded" {
			return tools.ResultErrorWithCode(tools.ErrorUnsupported, "Pod 身份未确认，未读取日志。"), nil
		}
		q.ObservationID = observed.ExecutionID
	}
	result, err := t.read(ctx, t.name, q, 0)
	if err != nil {
		return result, err
	}
	if includeUsage && tools.Present(result).Ok {
		data, ok := result.Data.(map[string]any)
		if ok {
			var usage tools.ToolResult
			if t.disabled("get_node_usage") {
				usage = tools.ResultErrorWithCode(tools.ErrorUnsupported, "节点用量能力已禁用")
			} else {
				usage, err = t.engine.readAggregate(ctx, t.run, "node_metrics", scanread.Query{Name: q.Name})
			}
			if err != nil || !tools.Present(usage).Ok {
				data["partial"] = true
				data["usageUnavailable"] = true
				data["usageNote"] = "节点指标未取得，资源状态仍可用"
			} else {
				data["usage"] = usage.Data
			}
		}
	}
	if t.name == "get_resource" {
		return t.storage(ctx, q, result)
	}
	if t.name == "list_resources" && q.OwnerUID != "" {
		return t.filterOwner(ctx, q, result)
	}
	return result, nil
}

func (t remoteResourceTool) read(ctx context.Context, name string, q ktools.RemoteReadQuery, ordinal int) (tools.ToolResult, error) {
	bytes, _ := json.Marshal(q)
	call, err := t.engine.beginToolCall(ctx, "structured-"+name, ordinal, string(bytes))
	if err != nil {
		if rejected, ok := toolCallRejection(err); ok {
			return rejected, nil
		}
		return tools.ToolResult{}, err
	}
	proposal, err := t.engine.API.ProposeResourceRead(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, name, q)
	if err != nil {
		return resourceReadFailure(err)
	}
	view, err := t.engine.waitExecution(ctx, t.run, proposal)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var receipt struct {
		Confirmed bool              `json:"confirmed"`
		Result    *tools.ToolResult `json:"resourceResult"`
		Next      string            `json:"nextPageCursor"`
		ExitCode  *int              `json:"exitCode"`
	}
	if view.Result == nil || json.Unmarshal(view.Result.Summary, &receipt) != nil || !receipt.Confirmed || receipt.Result == nil {
		return tools.ResultErrorWithCode(tools.ErrorUnsupported, "读取未获得可确认的结果。"), nil
	}
	if view.Status != "succeeded" || receipt.ExitCode != nil && *receipt.ExitCode != 0 {
		if receipt.Result.ErrorCode == "" {
			receipt.Result.ErrorCode = tools.Present(*receipt.Result).ErrorCode
			if receipt.Result.ErrorCode == "" {
				receipt.Result.ErrorCode = tools.ErrorToolFailed
			}
		}
	}
	if name == "list_resources" {
		if data, ok := receipt.Result.Data.(map[string]any); ok {
			if receipt.Next != "" {
				data["continue"] = proposal.ExecutionID
				data["incomplete"] = true
			}
			data["executionId"] = proposal.ExecutionID
		}
	}
	return *receipt.Result, nil
}

func resourceReadFailure(err error) (tools.ToolResult, error) {
	var failure *controlclient.APIError
	if errors.As(err, &failure) && failure.Status == 403 {
		if failure.Code=="DESTROY_BOUNDARY"{return tools.ResultErrorWithCode(tools.ErrorScopeDenied,"当前范围未授予 destroy，无法执行删除。数据可能不可恢复。可先只读取证、评估扩容或备份，请联系云平台管理员授权。"),nil}
		code := tools.ErrorScopeDenied
		if failure.Code == "POLICY_DENIED" {
			code = tools.ErrorPolicyDenied
		}
		return tools.ResultErrorWithCode(code, "该读取未通过当前权限或禁用策略校验，未派发；不得改用其他入口绕过拒绝。"), nil
	}
	return tools.ToolResult{}, err
}

func (t remoteResourceTool) storage(ctx context.Context, q ktools.RemoteReadQuery, result tools.ToolResult) (tools.ToolResult, error) {
	data, ok := result.Data.(map[string]any)
	if !ok || data["error"] != nil {
		return result, nil
	}
	var related ktools.RemoteReadQuery
	switch q.Kind {
	case "PersistentVolumeClaim":
		name, _ := data["volumeName"].(string)
		if name == "" {
			return result, nil
		}
		related = ktools.RemoteReadQuery{Kind: "PersistentVolume", Name: name}
	case "PersistentVolume":
		claim, ok := data["claim"].(map[string]any)
		if !ok {
			return result, nil
		}
		ns, _ := claim["namespace"].(string)
		name, _ := claim["name"].(string)
		if ns == "" || name == "" {
			return result, nil
		}
		related = ktools.RemoteReadQuery{Kind: "PersistentVolumeClaim", Namespace: ns, Name: name}
	default:
		return result, nil
	}
	if related.Disabled("get_resource", t.disabled) {
		data["partial"] = true
		data["relatedLookup"] = "disabled"
		return result, nil
	}
	peer, err := t.read(ctx, "get_resource", related, 1)
	other, ok := peer.Data.(map[string]any)
	if err != nil || !ok || other["error"] != nil {
		data["partial"] = true
		data["relatedLookup"] = "unavailable"
		return result, nil
	}
	delete(data, "relatedVolumeError")
	delete(data, "relatedClaimError")
	delete(data, "partial")
	data["relatedResource"] = other
	if q.Kind == "PersistentVolumeClaim" {
		claim, ok := other["claim"].(map[string]any)
		data["reciprocalBindingConfirmed"] = ok && claim["uid"] == data["uid"] && claim["namespace"] == q.Namespace && claim["name"] == q.Name
	} else {
		claim, _ := data["claim"].(map[string]any)
		data["reciprocalBindingConfirmed"] = claim != nil && claim["uid"] != "" && claim["uid"] == other["uid"] && other["volumeName"] == q.Name
	}
	return result, nil
}

func (t remoteResourceTool) filterOwner(ctx context.Context, q ktools.RemoteReadQuery, result tools.ToolResult) (tools.ToolResult, error) {
	data, ok := result.Data.(map[string]any)
	if !ok || data["error"] != nil {
		return result, nil
	}
	owners := map[string]string{q.OwnerUID: q.OwnerKind}
	if q.OwnerKind == "Deployment" {
		owners = map[string]string{}
		related := ktools.RemoteReadQuery{Kind: "ReplicaSet", Namespace: q.Namespace, Limit: 200, OwnerKind: "Deployment", OwnerUID: q.OwnerUID}
		if related.Disabled("list_resources", t.disabled) {
			data["incomplete"] = true
			data["ownerLookup"] = "disabled"
			data["unfilteredSourceItems"] = data["items"]
			data["items"], data["count"] = []any{}, 0
			return result, nil
		}
		rs, err := t.read(ctx, "list_resources", related, 1)
		list, ok := rs.Data.(map[string]any)
		if err != nil || !ok || list["error"] != nil {
			data["incomplete"] = true
			data["ownerLookup"] = "unavailable"
			data["unfilteredSourceItems"] = data["items"]
			data["items"], data["count"] = []any{}, 0
			return result, nil
		}
		if more, _ := list["hasMore"].(bool); more {
			data["incomplete"] = true
			data["ownerLookup"] = "partial"
		}
		items, _ := list["items"].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if ownedBy(item, map[string]string{q.OwnerUID: "Deployment"}) {
				uid, _ := item["uid"].(string)
				owners[uid] = "ReplicaSet"
			}
		}
	}
	items, _ := data["items"].([]any)
	kept := make([]any, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if ownedBy(item, owners) {
			kept = append(kept, item)
		}
	}
	data["sourcePageCount"] = len(items)
	data["items"], data["count"] = kept, len(kept)
	data["owner"] = map[string]string{"kind": q.OwnerKind, "uid": q.OwnerUID}
	result.Text = fmt.Sprintf("%s page: %d matching items", q.Kind, len(kept))
	return result, nil
}
func ownedBy(item map[string]any, owners map[string]string) bool {
	refs, _ := item["ownerReferences"].([]any)
	for _, raw := range refs {
		ref, _ := raw.(map[string]any)
		uid, _ := ref["uid"].(string)
		controller, _ := ref["controller"].(bool)
		if controller && uid != "" && owners[uid] == ref["kind"] {
			return true
		}
	}
	return false
}
