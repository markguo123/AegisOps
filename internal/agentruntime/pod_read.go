package agentruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	"k8s.io/apimachinery/pkg/util/validation"
)

type podReadTool struct {
	engine              *GeneralEngine
	run                 controlclient.RunClaim
	allowCandidates     bool
	allowEvents         bool
	namespace           string
	discoveryNamespaces []string
}

func (podReadTool) Name() string { return "get_pod" }
func (podReadTool) Description() string {
	return "查询 Pod 状态、容器诊断和近期事件。指定命名空间时优先精确查询。省略命名空间时，按会话授权范围查找候选；发现唯一且已查全的精确匹配后读取详情。"
}
func (podReadTool) InputSchema() any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"name"},
		"properties": map[string]any{
			"namespace": map[string]string{"type": "string"},
			"name":      map[string]string{"type": "string"},
		},
	}
}
func (podReadTool) IsReadOnly(json.RawMessage) bool      { return true }
func (podReadTool) Risk(json.RawMessage) model.RiskLevel { return model.RiskSafe }

func (t podReadTool) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var target namedTarget
	if err := decodeObjectArguments(args, &target); err != nil || len(validation.IsDNS1123Subdomain(target.Name)) != 0 {
		return tools.ResultError("Pod 名称或命名空间无效。"), nil
	}
	if target.Namespace == "" {
		target.Namespace = t.namespace
	}
	if target.Namespace == "" {
		return t.discoverAcrossNamespaces(ctx, target.Name)
	}
	if !validNamedTarget(target.Namespace, target.Name) {
		return tools.ResultError("Pod 名称或命名空间无效。"), nil
	}
	return t.readNamedPod(ctx, target)
}

func (t podReadTool) readNamedPod(ctx context.Context, target namedTarget) (tools.ToolResult, error) {
	call, err := t.engine.beginToolCall(ctx, "pod", 0, target.Namespace+"/"+target.Name)
	if err != nil {
		if rejection, ok := toolCallRejection(err); ok {
			return rejection, nil
		}
		return tools.ToolResult{}, err
	}
	proposal, err := t.engine.API.ProposePodRead(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, target.Namespace, target.Name)
	if err != nil {
		return tools.ToolResult{}, err
	}
	view, err := t.engine.waitExecution(ctx, t.run, proposal)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var result struct {
		Confirmed    bool `json:"confirmed"`
		ObjectStatus *struct {
			UID                 string          `json:"uid"`
			Found               bool            `json:"found"`
			Phase               string          `json:"phase"`
			Diagnostic          json.RawMessage `json:"podDiagnostic"`
			DiagnosticTruncated bool            `json:"podDiagnosticTruncated"`
		} `json:"objectStatus"`
	}
	if view.Result == nil || json.Unmarshal(view.Result.Summary, &result) != nil || !result.Confirmed || result.ObjectStatus == nil {
		return tools.ResultError("Pod 查询未获得可确认的观测。"), nil
	}
	data := map[string]any{"namespace": target.Namespace, "name": target.Name, "found": result.ObjectStatus.Found, "phase": result.ObjectStatus.Phase}
	if len(result.ObjectStatus.Diagnostic) != 0 {
		data["pod"] = result.ObjectStatus.Diagnostic
	}
	if result.ObjectStatus.DiagnosticTruncated {
		data["diagnosticTruncated"] = true
	}
	if !result.ObjectStatus.Found && t.allowCandidates {
		candidates, err := t.findCandidates(ctx, target, 0)
		if err == nil {
			data["candidates"] = candidates
		} else {
			data["candidateLookup"] = readLookupStatus(err)
		}
	}
	if result.ObjectStatus.Found && t.allowEvents {
		if result.ObjectStatus.UID == "" {
			data["eventLookup"] = "unconfirmed"
		} else {
			sample, err := t.readEvents(ctx, target, proposal.ExecutionID)
			if err != nil {
				data["eventLookup"] = readLookupStatus(err)
			} else {
				data["eventSample"] = sample
			}
		}
	}
	return tools.ToolResult{
		Data: data,
		Text: fmt.Sprintf("已查询 Pod %s/%s", target.Namespace, target.Name),
	}, nil
}

func (t podReadTool) findCandidates(ctx context.Context, target namedTarget, ordinal int) (json.RawMessage, error) {
	call, err := t.engine.beginToolCall(ctx, "pod-candidates", ordinal, target.Namespace+"/"+target.Name)
	if err != nil {
		return nil, err
	}
	proposal, err := t.engine.API.ProposePodCandidates(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, target.Namespace, target.Name)
	if err != nil {
		return nil, err
	}
	view, err := t.engine.waitExecution(ctx, t.run, proposal)
	if err != nil {
		return nil, err
	}
	var receipt struct {
		Confirmed  bool            `json:"confirmed"`
		Candidates json.RawMessage `json:"podCandidates"`
	}
	if view.Status != "succeeded" || view.Result == nil || json.Unmarshal(view.Result.Summary, &receipt) != nil ||
		!receipt.Confirmed || len(receipt.Candidates) == 0 || string(receipt.Candidates) == "null" {
		return nil, errors.New("Pod candidate lookup not confirmed")
	}
	return receipt.Candidates, nil
}

func readLookupStatus(err error) string {
	var failure *controlclient.APIError
	if errors.As(err, &failure) && failure.Status == 403 {
		return "denied"
	}
	return "unconfirmed"
}

func (t podReadTool) readEvents(ctx context.Context, target namedTarget, observationID string) (json.RawMessage, error) {
	call, err := t.engine.beginToolCall(ctx, "pod-events", 0, observationID)
	if err != nil {
		return nil, err
	}
	proposal, err := t.engine.API.ProposePodEvents(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, target.Namespace, target.Name, observationID)
	return t.waitEvents(ctx, proposal, err)
}

func (t podReadTool) waitEvents(ctx context.Context, proposal controlclient.RunExecutionProposal, err error) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	view, err := t.engine.waitExecution(ctx, t.run, proposal)
	if err != nil {
		return nil, err
	}
	var receipt struct {
		Confirmed bool            `json:"confirmed"`
		Events    json.RawMessage `json:"podEvents"`
	}
	if view.Status != "succeeded" || view.Result == nil || json.Unmarshal(view.Result.Summary, &receipt) != nil ||
		!receipt.Confirmed || len(receipt.Events) == 0 || string(receipt.Events) == "null" {
		return nil, errors.New("Pod event lookup not confirmed")
	}
	return receipt.Events, nil
}

func (t podReadTool) discoverAcrossNamespaces(ctx context.Context, name string) (tools.ToolResult, error) {
	if !t.allowCandidates || len(t.discoveryNamespaces) == 0 {
		return tools.ResultError("请指定 Pod 所在的命名空间。"), nil
	}
	// A fixed fanout bounds a single turn even when coverage has many namespaces.
	namespaces := t.discoveryNamespaces[:min(8, len(t.discoveryNamespaces))]
	type item struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Match     string `json:"match"`
	}
	type page struct {
		Items      []item `json:"items"`
		Incomplete bool   `json:"incomplete"`
	}
	pages := make([]page, len(namespaces))
	var wait sync.WaitGroup
	for i, namespace := range namespaces {
		wait.Add(1)
		go func() {
			defer wait.Done()
			raw, err := t.findCandidates(ctx, namedTarget{Namespace: namespace, Name: name}, i)
			if err != nil || json.Unmarshal(raw, &pages[i]) != nil {
				pages[i].Incomplete = true
			}
		}()
	}
	wait.Wait()
	if ctx.Err() != nil {
		return tools.ToolResult{}, ctx.Err()
	}
	incomplete := len(namespaces) != len(t.discoveryNamespaces)
	exact, prefix := make([]item, 0), make([]item, 0)
	for _, page := range pages {
		incomplete = incomplete || page.Incomplete
		for _, candidate := range page.Items {
			if candidate.Match == "exact" {
				exact = append(exact, candidate)
			} else {
				prefix = append(prefix, candidate)
			}
		}
	}
	if len(exact) == 1 && !incomplete {
		return t.readNamedPod(ctx, namedTarget{Namespace: exact[0].Namespace, Name: exact[0].Name})
	}
	items := prefix
	if len(exact) != 0 {
		items = exact
	}
	if len(items) > 20 {
		items, incomplete = items[:20], true
	}
	return tools.ToolResult{
		Data: map[string]any{"items": items, "incomplete": incomplete},
		Text: fmt.Sprintf("Pod 候选 %d 个", len(items)),
	}, nil
}

type namespaceEventsTool struct{ podReadTool }

func (namespaceEventsTool) Name() string { return "get_events" }

func (namespaceEventsTool) Description() string {
	return "查询授权命名空间的近期 Kubernetes 事件。省略命名空间时使用会话命名空间。结果可能因分页或长度限制未查全。"
}

func (namespaceEventsTool) InputSchema() any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"namespace":    map[string]string{"type": "string"},
			"kind":         map[string]string{"type": "string"},
			"name":         map[string]string{"type": "string"},
			"uid":          map[string]string{"type": "string"},
			"type":         map[string]string{"type": "string"},
			"sinceSeconds": map[string]any{"type": "integer", "minimum": 1},
			"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
		},
	}
}

func (t namespaceEventsTool) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var input struct {
		Namespace string `json:"namespace"`
		model.KubernetesEventQuery
	}
	if err := decodeObjectArguments(args, &input); err != nil {
		return tools.ResultError("命名空间参数无效。"), nil
	}
	if input.Namespace == "" {
		input.Namespace = t.namespace
	}
	if len(validation.IsDNS1123Label(input.Namespace)) != 0 {
		return tools.ResultError("请指定有效的命名空间。"), nil
	}
	if _, _, err := input.Filter(time.Time{}); err != nil {
		return tools.ResultError("事件过滤参数无效。"), nil
	}
	key, err := json.Marshal(input)
	if err != nil {
		return tools.ToolResult{}, err
	}
	call, err := t.engine.beginToolCall(ctx, "namespace-events", 0, string(key))
	if err != nil {
		if rejection, ok := toolCallRejection(err); ok {
			return rejection, nil
		}
		return tools.ToolResult{}, err
	}
	proposal, err := t.engine.API.ProposeFilteredNamespaceEvents(ctx, rand.Text(), t.run.RunID, t.run.ClaimGeneration, call, input.Namespace, input.KubernetesEventQuery)
	events, err := t.waitEvents(ctx, proposal, err)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Text: fmt.Sprintf("已查询命名空间 %s 的近期事件", input.Namespace), Data: events}, nil
}
