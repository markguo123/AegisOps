package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/model"
)

// WriteRunner 是写操作执行器接口（internal/executor 实现，架构测试守护写边界）。
// 当前只有 RunKubectl 被实际调用；其他方法为未来预留（scan 后自动修复等内部场景）。
type WriteRunner interface {
	RunKubectl(ctx context.Context, command string) (executor.Result, error)
	ScaleDeployment(ctx context.Context, namespace, name string, replicas int32) (executor.Result, error)
	PatchDeployment(ctx context.Context, namespace, name, patch string) (executor.Result, error)
	PatchConfigMap(ctx context.Context, namespace, name, patch string) (executor.Result, error)
	RestartRollout(ctx context.Context, namespace, name string) (executor.Result, error)
	LabelResource(ctx context.Context, kind, namespace, name, key, value string) (executor.Result, error)
	DeletePod(ctx context.Context, namespace, name string, gracePeriodSeconds *int64) (executor.Result, error)
}

// CommandDescriber 是写工具的可选接口：为审批卡片提供人类可读的命令与变更说明。
// kubectlTool 不实现此接口——命令字符串已在 parameters.command 里，审批面板直接展示即可。
type CommandDescriber interface {
	Describe(input json.RawMessage) (command, change string)
}

// NewWriteTools 创建写操作 Tool：只有一个通用 kubectl 工具。
//
// 历史：v2.0.8 之前 shell 被 parse.go 硬拒，无法用 kubectl 构造写命令，
// 因此被迫注册了 6 个结构化写工具（scale_deployment/patch_deployment 等）走 client-go typed client。
// v2.0.8 放开 shell 后，kubectl 工具已能覆盖全部写操作，6 个结构化工具成为过渡产物被删除。
// executor.Runner 的 typed client 实现保留（WriteRunner 接口不动），留作未来内部场景。
func NewWriteTools(runner WriteRunner) []Tool {
	return []Tool{
		&kubectlTool{runner: runner},
	}
}

// kubectlTool：唯一的写操作工具。
//
// 覆盖全部写操作（scale/patch/restart/label/delete/apply/edit…）和读操作（get/list/describe/logs/events）。
// 可证明只读的单命令/组合（含受控管道与 &&/||/;）自动执行；
// 写命令及未证明只读的 shell 构造必须走人工审批。
// 禁止：交互式命令（edit/attach/port-forward/proxy/run/cp/debug）、读取 Secret 资源、--raw 参数。
type kubectlTool struct{ runner WriteRunner }

// Availability 声明 kubectl 二进制前提：缺二进制是 FAILED，
// 错误原文必须告知用户，而不是让模型把环境故障当命令写错反复重试。
func (t *kubectlTool) Availability(ctx context.Context) ToolAvailability {
	if r, ok := t.runner.(interface{ KubectlBinaryStatus() (bool, string) }); ok {
		if available, reason := r.KubectlBinaryStatus(); !available {
			return ToolAvailability{
				State:    AvailabilityFailed,
				Reason:   "kubectl 二进制不可用：" + reason,
				Remedy:   "请管理员安装 kubectl 或配置 kubernetes.kubectl_path 后重启服务；期间改用结构化只读工具",
				SetupURL: "docs/reference/V4配置入口.md",
			}
		}
	}
	return ToolAvailability{State: AvailabilityEnabled}
}

// CheckClusterAccess 在审批前探测已知内置资源的写权限。探测失败时不阻断，
// 因为 SAR 自身不可用不等于业务操作不可用；明确返回 allowed=false 时才阻断。
func (t *kubectlTool) CheckClusterAccess(ctx context.Context, input json.RawMessage) error {
	args, err := ParseArgs(input, "command")
	if err != nil {
		return nil
	}
	command := args["command"]
	if approval.IsReadOnlyCommand(command) {
		return nil
	}
	target := approval.ParseCommandTarget(command)
	if target.Operation == "" || target.Kind == "" {
		return nil
	}
	checker, ok := t.runner.(interface {
		CanI(context.Context, string, string, string, string, string) (bool, error)
	})
	if !ok {
		return nil
	}
	if target.Operation == "exec" {
		group, resource, verb := "", "pods/exec", "create"
		allowed, err := checker.CanI(ctx, verb, group, resource, target.Namespace, target.Name)
		if err != nil {
			return nil
		}
		if !allowed {
			return fmt.Errorf("RBAC_DENIED: 当前执行身份不能在 namespace %q 对 Pod %q 执行非交互 exec", target.Namespace, target.Name)
		}
		return nil
	}
	group, resource, ok := kubectlResourceForKind(target.Kind)
	if !ok {
		return nil
	}
	verb := target.Operation
	switch verb {
	case "scale":
		verb = "update"
	case "rollout restart", "rollout undo":
		verb = "patch"
	case "apply":
		verb = "patch"
	}
	allowed, err := checker.CanI(ctx, verb, group, resource, target.Namespace, target.Name)
	if err != nil {
		return nil
	}
	if !allowed {
		return fmt.Errorf("RBAC_DENIED: 当前执行身份不能在 namespace %q 对 %s 执行 %s", target.Namespace, resource, verb)
	}
	return nil
}

func kubectlResourceForKind(kind string) (group, resource string, ok bool) {
	switch strings.ToLower(kind) {
	case "events", "event", "ev":
		return "", "events", true
	case "endpoints", "ep":
		return "", "endpoints", true
	case "endpointslice", "endpointslices":
		return "discovery.k8s.io", "endpointslices", true
	case "storageclass", "storageclasses", "sc":
		return "storage.k8s.io", "storageclasses", true
	case "horizontalpodautoscaler", "horizontalpodautoscalers", "hpa":
		return "autoscaling", "horizontalpodautoscalers", true
	case "poddisruptionbudget", "poddisruptionbudgets", "pdb":
		return "policy", "poddisruptionbudgets", true
	case "deployment", "deployments", "deploy":
		return "apps", "deployments", true
	case "statefulset", "statefulsets":
		return "apps", "statefulsets", true
	case "daemonset", "daemonsets":
		return "apps", "daemonsets", true
	case "replicaset", "replicasets":
		return "apps", "replicasets", true
	case "pod", "pods":
		return "", "pods", true
	case "service", "services", "svc":
		return "", "services", true
	case "configmap", "configmaps":
		return "", "configmaps", true
	case "persistentvolumeclaim", "persistentvolumeclaims", "pvc", "pvcs":
		return "", "persistentvolumeclaims", true
	case "persistentvolume", "persistentvolumes", "pv", "pvs":
		return "", "persistentvolumes", true
	case "namespace", "namespaces", "ns":
		return "", "namespaces", true
	case "ingress", "ingresses":
		return "networking.k8s.io", "ingresses", true
	case "networkpolicy", "networkpolicies":
		return "networking.k8s.io", "networkpolicies", true
	case "job", "jobs":
		return "batch", "jobs", true
	case "cronjob", "cronjobs":
		return "batch", "cronjobs", true
	case "clusterrole", "clusterroles":
		return "rbac.authorization.k8s.io", "clusterroles", true
	case "clusterrolebinding", "clusterrolebindings":
		return "rbac.authorization.k8s.io", "clusterrolebindings", true
	default:
		return "", "", false
	}
}

// SchemaMetadata 说明 kubectl 工具的读写/风险动态性：命令是否只读取决于具体命令。
// 可证明只读的单命令/组合（含管道 |、&&/||、; 与受控过滤器 grep/head/tail/sort/
// uniq/wc/cut/tr/jq）自动执行；写命令及未证明只读的 shell 构造必须走人工审批。
func (t *kubectlTool) SchemaMetadata() string {
	return "[READ/WRITE][RISK: DEPENDS ON COMMAND][APPROVAL REQUIRED FOR WRITE OR UNPROVEN SHELL]"
}

func (t *kubectlTool) Name() string { return "kubectl" }
func (t *kubectlTool) Description() string {
	if runner, ok := t.runner.(interface{ ProxiedKubectl() bool }); ok && runner.ProxiedKubectl() {
		return "执行绑定集群的 kubectl argv 命令。资源和 namespace 权限由统一 Authorizer 对实际 API 请求校验。支持 set image、label、annotate、scale、patch、rollout 等现有资源变更，无须转换为 patch；变更逐次真人审批。可证明只读查询及受控 grep/head/tail/jq 管道自动执行。禁止真实 Shell、解释器、插件、本地文件/URL输入、目标/身份覆盖和直接 Secret 访问。创建使用 create_resource 提案通道，exec 优先使用 exec_pod；exec 由服务端判定低风险自动执行或逐次审批。命令描述不表示当前用户有权。遇权限拒绝停止同义重试；未知执行结果不得重复写入。"
	}
	return "执行 kubectl 命令。支持 shell 构造（pipe |、heredoc <<EOF、redirect >、&& / ||、command substitution $() 等）。\n只读命令自动执行：单条 get/describe/logs/events/top/explain 与可证明只读的组合（kubectl get po -A | grep mysql、kubectl get pods -n team-a | grep -E 'mysql|redis' | head -n 20、kubectl get pods -n team -o json | jq -r '.items[].metadata.name'、以及 &&/||/; 连接的多条只读查询）无需审批；组合内允许的过滤器只有 grep、head、tail、sort、uniq、wc、cut、tr、jq，且参数受限、只处理管道输入。\n写命令及未证明只读的 shell 构造必须走人工审批：awk、sed、xargs、解释器、curl/wget、重定向、命令替换、环境赋值、后台任务与未知参数都不会自动执行。\n非交互 exec 仅允许 `kubectl exec <pod> -n <ns> -- <command>`，服务端确认低风险时自动执行，其余受限诊断逐次真人审批；-i/-t/--stdin/--tty 禁止。\n禁止：edit/attach/port-forward/proxy/run/cp/debug、读取 Secret 资源、--raw 参数。Secret 元数据用 get_secret_info，明文诊断只用 get_secret_value。\n流式命令（logs -f/get -w）以固定超时采样部分输出。输出自动脱敏并截断。\n数据销毁类边界：delete pvc / pv / namespace 需要该范围显式 destroy 授权；未授权时首轮即返回平台边界标准话术，不要反复试探或改用其他工具绕过。"
}
func (t *kubectlTool) InputSchema() any {
	return objSchema(map[string]any{
		"command": strProp("完整 kubectl 命令，如 kubectl get pods -n default 或 kubectl scale deployment/payment-api --replicas=5"),
	}, "command")
}
func (t *kubectlTool) Execute(ctx context.Context, input json.RawMessage) (ToolResult, error) {
	args, err := ParseArgs(input, "command")
	if err != nil {
		return ResultError(err.Error()), nil
	}
	// 数据销毁类最小 UID 校验（V4 P3 §3.7(6)）：delete 前后各读一次目标 UID，
	// 变化事实必须进入结果与答案，不允许静默省略。
	uidBefore, uidRef, uidReadable := t.destroyUIDBefore(ctx, args["command"])
	res, err := t.runner.RunKubectl(ctx, args["command"])
	if err != nil {
		msg := err.Error()
		// v2.0.9: 区分"环境缺 kubectl 二进制"和"命令本身写错/集群问题"，
		// 前者不是 LLM 能修好的，不能让 LLM 反复重试。
		if isKubectlMissingError(msg) {
			return ToolResult{
				Text: "SYSTEM_UNAVAILABLE",
				Data: map[string]any{
					"kind":    "kubectl_binary_missing",
					"message": "未检测到 kubectl 二进制，写操作不可用。请安装 kubectl 或在配置中设置 kubernetes.kubectl_path。只读操作（scan_cluster / get_resource 等）继续可用，它们走 client-go typed client 不依赖 kubectl 二进制。",
				},
				Truncated: true,
			}, nil
		}
		return ExecutionError(err), nil
	}
	if !approval.IsReadOnlyCommand(args["command"]) && res.ExecutionLocation != "pod" {
		target := approval.ParseCommandTarget(args["command"])
		if target.Name != "" && target.Kind != "" && target.Operation != "" && target.Operation != "exec" {
			res.VerificationTarget = &executor.VerificationTarget{
				Kind: target.Kind, Namespace: target.Namespace, Name: target.Name, Operation: target.Operation,
			}
		}
		if res.ExitCode == 0 && !res.TimedOut && !res.StreamTimeout {
			res.SubmissionStatus = "command_succeeded"
			res.SymptomStatus = "unverified"
		}
	}
	text := extractKubectlSummary(res)
	if uidReadable {
		check := t.destroyUIDAfter(ctx, uidRef, uidBefore, res)
		if res.Verification == nil {
			res.Verification = map[string]any{}
		}
		res.Verification["uid_check"] = check
		text += "\n" + uidCheckDisclosure(check)
	}
	return ToolResult{
		Text: text,
		Data: res,
	}, nil
}

// destroyUIDBefore 在数据销毁类 delete 执行前读取目标 UID（best-effort）。
// 返回 before UID、对象引用与是否启用校验；非销毁命令或读取器不可用时不启用。
func (t *kubectlTool) destroyUIDBefore(ctx context.Context, command string) (string, executor.ObjectRef, bool) {
	target := approval.ParseCommandTarget(command)
	if target.Operation != "delete" || target.Name == "" || !isDestroyKind(target.Kind) {
		return "", executor.ObjectRef{}, false
	}
	reader, ok := t.runner.(interface {
		GetObjectStatus(context.Context, executor.ObjectRef) (executor.ObjectStatus, error)
	})
	if !ok {
		return "", executor.ObjectRef{}, false
	}
	group, resource, ok := kubectlResourceForKind(target.Kind)
	if !ok {
		return "", executor.ObjectRef{}, false
	}
	ref, ok := versionedObjectRef(authz.Target{
		Resource: group + "/" + resource, Namespace: target.Namespace,
		Name: target.Name, ClusterScoped: clusterKinds[strings.ToLower(target.Kind)],
	})
	if !ok {
		return "", executor.ObjectRef{}, false
	}
	state, err := reader.GetObjectStatus(ctx, ref)
	if err != nil || !state.Found {
		return "", ref, true
	}
	return state.UID, ref, true
}

// destroyUIDAfter 执行后回读目标并生成 UID 校验事实。
func (t *kubectlTool) destroyUIDAfter(ctx context.Context, ref executor.ObjectRef, before string, res executor.Result) map[string]any {
	check := map[string]any{"uid_before": before, "executed": res.ExitCode == 0 && !res.TimedOut && !res.StreamTimeout}
	if !check["executed"].(bool) {
		check["status"] = "not_executed"
		return check
	}
	reader, ok := t.runner.(interface {
		GetObjectStatus(context.Context, executor.ObjectRef) (executor.ObjectStatus, error)
	})
	if !ok {
		check["status"] = "unreadable"
		return check
	}
	state, err := reader.GetObjectStatus(ctx, ref)
	if err != nil {
		check["status"] = "unreadable"
		return check
	}
	check["uid_after"] = state.UID
	check["found_after"] = state.Found
	switch {
	case before == "":
		check["status"] = "before_missing"
	case !state.Found:
		check["status"] = "destroyed"
	case state.UID != before:
		check["status"] = "recreated"
	default:
		check["status"] = "unchanged"
	}
	return check
}

// uidCheckDisclosure 把 UID 校验事实渲染为必须进入答案的中文披露。
func uidCheckDisclosure(check map[string]any) string {
	before, _ := check["uid_before"].(string)
	after, _ := check["uid_after"].(string)
	switch check["status"] {
	case "destroyed":
		return fmt.Sprintf("UID 校验（必须写入答案）：删除前 UID=%s，删除后对象已不存在，销毁已生效。", before)
	case "recreated":
		return fmt.Sprintf("UID 校验（必须写入答案）：删除前 UID=%s，删除后同名对象 UID=%s——对象已被重建（如控制器重建），不是原实例，必须单独披露。", before, after)
	case "unchanged":
		return fmt.Sprintf("UID 校验（必须写入答案）：删除前后 UID 均为 %s，对象仍然存在，删除未生效或仍在终止中，必须如实告知用户。", before)
	case "before_missing":
		return "UID 校验（必须写入答案）：删除前目标已不存在或不可读，无法证明本次删除销毁了数据，必须标注为未取证。"
	case "not_executed":
		return "UID 校验（必须写入答案）：命令未成功执行，未发生销毁。"
	default:
		return "UID 校验（必须写入答案）：删除后状态回读失败，销毁是否生效未取证，必须标注为待验证。"
	}
}

// isKubectlMissingError 检测 executor 返回的错误是否为"kubectl 二进制不存在"。
// 错误来源：executor/kubectl.go exec.LookPath 检测（L41-43）。
func isKubectlMissingError(msg string) bool {
	for _, kw := range []string{"not found in PATH", "executable file not found", "kubectl not found"} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}
func (t *kubectlTool) podExecAutoApproved(r cmdplan.PodExecRequest) bool {
	if runner, ok := t.runner.(interface {
		PodExecAutoApproved(cmdplan.PodExecRequest) bool
	}); ok {
		return runner.PodExecAutoApproved(r)
	}
	return cmdplan.PodExecAutoReadOnly(r)
}
func (t *kubectlTool) IsReadOnly(input json.RawMessage) bool {
	args, err := ParseArgs(input, "command")
	if err != nil {
		return false
	}
	if r, matched, err := cmdplan.ParsePodExec(args["command"]); matched {
		return err == nil && t.podExecAutoApproved(r)
	}
	return approval.IsReadOnlyCommand(args["command"])
}
func (t *kubectlTool) Risk(input json.RawMessage) model.RiskLevel {
	args, err := ParseArgs(input, "command")
	if err != nil {
		return model.RiskCritical
	}
	if r, matched, err := cmdplan.ParsePodExec(args["command"]); matched {
		if err == nil && t.podExecAutoApproved(r) {
			return model.RiskLow
		}
		return model.RiskHigh
	}
	if runner, ok := t.runner.(interface{ ProxiedKubectl() bool }); ok && runner.ProxiedKubectl() && !approval.IsReadOnlyCommand(args["command"]) {
		return model.RiskHigh
	}
	return approval.ClassifyCommand(args["command"])
}

func (t *kubectlTool) RequiresHumanApproval(input json.RawMessage) bool {
	args, err := ParseArgs(input, "command")
	if err != nil {
		return false
	}
	if r, matched, err := cmdplan.ParsePodExec(args["command"]); matched {
		return err != nil || !cmdplan.PodExecAutoReadOnly(r)
	}
	if runner, ok := t.runner.(interface{ ProxiedKubectl() bool }); ok && runner.ProxiedKubectl() && !approval.IsReadOnlyCommand(args["command"]) {
		return true
	}
	return approval.ParseCommandTarget(args["command"]).Operation == "exec"
}

// extractKubectlSummary 从 executor.Result 中提取给 LLM 和前端的一行摘要文本。
// 成功时：取 Stdout 前 200 字符（去除空行）；失败时：拼接 ExitCode + Stderr。
// 过滤阶段无匹配（grep 退出码 1）单独给出清晰结论，不能被当成查询失败。
func extractKubectlSummary(res executor.Result) string {
	if res.NoMatch {
		return "无匹配：过滤阶段没有命中任何行（查询本身成功，不是集群故障）"
	}
	if res.ExitCode != 0 {
		if res.Stderr != "" {
			return "exit=" + itoa(res.ExitCode) + " stderr: " + firstLine(res.Stderr)
		}
		return "exit=" + itoa(res.ExitCode)
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" {
		out = strings.TrimSpace(res.Stderr)
	}
	if out == "" {
		return "ok"
	}
	// 取前 200 字符做摘要，太长截断。
	runes := []rune(out)
	if len(runes) > 200 {
		out = string(runes[:200]) + "…"
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\n\r"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}
