package agent

import (
	"encoding/json"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

// verificationKey 归一化待验证目标标识（kind/ns/name 小写拼接）。
func verificationKey(kind, ns, name string) string {
	return strings.ToLower(kind) + "/" + strings.ToLower(ns) + "/" + strings.ToLower(name)
}

// trackVerification 维护本轮「已成功写入但尚未回读」的目标集合（V4 P2 §3.5(4)：
// change/create 执行后必须 verify）。写成功登记待验证；随后对同一目标的成功
// 只读回读将其清除。最终回答前仍有残留时由 Chat 强制一轮回读。
func trackVerification(call llm.ToolCall, tr tools.ToolResult, pending map[string]executor.VerificationTarget) {
	switch data := tr.Data.(type) {
	case executor.Result:
		registerExecVerification(&data, pending)
	case *executor.Result:
		registerExecVerification(data, pending)
	case map[string]any:
		if data["mode"] == tools.CreateModeApply {
			objects, _ := data["objects"].([]map[string]any)
			for _, item := range objects {
				if item["status"] != "applied" {
					continue
				}
				// 执行器已带 verify 结果的对象不再强制回读。
				if item["verify"] != nil {
					continue
				}
				name, _ := item["name"].(string)
				if name == "" {
					continue
				}
				kind, _ := item["kind"].(string)
				ns, _ := item["namespace"].(string)
				pending[verificationKey(kind, ns, name)] = executor.VerificationTarget{Kind: kind, Namespace: ns, Name: name}
			}
		}
	}
	clearVerifiedReadback(call, pending)
}

func registerExecVerification(res *executor.Result, pending map[string]executor.VerificationTarget) {
	if res == nil || res.VerificationTarget == nil {
		return
	}
	if res.ExitCode != 0 || res.TimedOut || res.StreamTimeout {
		return
	}
	t := res.VerificationTarget
	pending[verificationKey(t.Kind, t.Namespace, t.Name)] = *t
}

// clearVerifiedReadback 在成功的只读回读命中待验证目标时清除登记。
// 名称相同且 namespace 相容（任一为空视为相容）即认为回读了同一目标；
// kind 不参与匹配（滚动重启可读 Deployment 本身或其新 Pod）。
func clearVerifiedReadback(call llm.ToolCall, pending map[string]executor.VerificationTarget) {
	if len(pending) == 0 {
		return
	}
	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return
	}
	var name, ns string
	switch call.Name {
	case "get_resource", "diagnose_resource":
		name, _ = args["name"].(string)
		ns, _ = args["namespace"].(string)
	case "kubectl":
		cmd, _ := args["command"].(string)
		if !approval.IsReadOnlyCommand(cmd) {
			return
		}
		target := approval.ParseCommandTarget(cmd)
		name, ns = target.Name, target.Namespace
	default:
		return
	}
	if name == "" {
		return
	}
	for key, t := range pending {
		if !strings.EqualFold(t.Name, name) {
			continue
		}
		if t.Namespace != "" && ns != "" && !strings.EqualFold(t.Namespace, ns) {
			continue
		}
		delete(pending, key)
	}
}