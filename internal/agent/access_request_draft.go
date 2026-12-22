package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	"k8s.io/apimachinery/pkg/util/validation"
)

// requestDraftTool is a local presentation helper. It deliberately holds no
// store, authorizer, Kubernetes client or submit callback.
type requestDraftTool struct{ agent *Agent }

func (*requestDraftTool) Capability() tools.Capability { return tools.Capability{Domain: "local"} }

func (*requestDraftTool) Name() string { return "prepare_access_request" }
func (*requestDraftTool) Description() string {
	return "准备权限申请表草稿，不提交、不签发、不查询资产。只能复制当前用户消息在代码块/引用之外以集群：、Namespace：、应用：、环境：、团队：单独标注的原值；其他字段留空，不从聊天历史或集群证据推断。用户须在页面编辑、预览并确认提交。"
}
func (*requestDraftTool) InputSchema() any {
	p := map[string]any{}
	for _, k := range []string{"clusterName", "namespace", "application", "environment", "team"} {
		p[k] = map[string]any{"type": "string", "maxLength": 100}
	}
	return map[string]any{"type": "object", "additionalProperties": false, "properties": p}
}
func (*requestDraftTool) IsReadOnly(json.RawMessage) bool      { return true }
func (*requestDraftTool) Risk(json.RawMessage) model.RiskLevel { return model.RiskSafe }
func (t *requestDraftTool) Execute(_ context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	if t.agent == nil || t.agent.turn == nil {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "当前回合尚无用户输入"), nil
	}
	var in struct {
		ClusterName string `json:"clusterName"`
		Namespace   string `json:"namespace"`
		Application string `json:"application"`
		Environment string `json:"environment"`
		Team        string `json:"team"`
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil || d.Decode(new(any)) != io.EOF {
		return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "申请草稿字段无效"), nil
	}
	labels := map[string]string{"集群": "clusterName", "namespace": "namespace", "应用": "application", "环境": "environment", "团队": "team"}
	provided := map[string]string{}
	fenced := false
	for _, line := range strings.Split(t.agent.turn.Input, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || strings.HasPrefix(line, ">") {
			continue
		}
		line = strings.ReplaceAll(line, "：", ":")
		label, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if key := labels[strings.ToLower(strings.TrimSpace(label))]; key != "" {
			provided[key] = strings.TrimSpace(value)
		}
	}
	values := map[string]string{"clusterName": in.ClusterName, "namespace": in.Namespace, "application": in.Application, "environment": in.Environment, "team": in.Team}
	redactor := security.NewRedactor()
	for k, v := range values {
		if v == "" {
			continue
		}
		if !utf8.ValidString(v) || utf8.RuneCountInString(v) > 100 || strings.IndexFunc(v, unicode.IsControl) >= 0 || provided[k] != v {
			return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, fmt.Sprintf("%s 没有当前用户明确标注的原值，请留空并在表单确认", k)), nil
		}
		if k == "namespace" && len(validation.IsDNS1123Label(v)) > 0 {
			return tools.ResultErrorWithCode(tools.ErrorInvalidArgument, "Namespace 必须是具体名称"), nil
		}
		values[k] = redactor.Redact(v)
	}
	return tools.ToolResult{Data: map[string]any{"kind": "access_request_draft", "draft": values, "submitted": false}, Text: "已准备权限申请草稿，尚未提交。请打开表单，编辑并确认目标、能力、期限和用途。"}, nil
}
