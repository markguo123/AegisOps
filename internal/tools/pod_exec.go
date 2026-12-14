package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/model"
)

// ExecutionContextPreparer binds an execution plan before confirmation and
// consumes the actual human answer immediately before dispatch.
type ExecutionContextPreparer interface {
	PrepareExecutionContext(context.Context, json.RawMessage, string, string) (context.Context, error)
	AuthorizeExecutionContext(context.Context, json.RawMessage) (context.Context, error)
}

type PreparedApprovalPlanner interface {
	PreparedApproval(context.Context, json.RawMessage) ApprovalPlan
}

// PreparedHumanApproval 让执行准备阶段发现的证明降级（如容器缺 readlink）
// 把原本可自动执行的调用升级为逐次真人审批。
type PreparedHumanApproval interface {
	RequiresHumanApprovalPrepared(ctx context.Context, input json.RawMessage) bool
}

// PreparedAutoApproval 让执行准备阶段命中的人工只读租约把调用降级为自动执行。
// 租约由执行器在每条命令上复核目标、权限、次数与硬拒绝，这不是缓存或批量批准。
type PreparedAutoApproval interface {
	AllowsPreparedAuto(ctx context.Context, input json.RawMessage) bool
}

// ExecutionLeaseRevoker 允许 Agent 在用户拒绝审批时撤销该会话的只读租约。
type ExecutionLeaseRevoker interface {
	RevokeExecLeases(session string)
}

func runnerAllowsPreparedAuto(ctx context.Context, runner any) bool {
	if r, ok := runner.(interface {
		PodExecLeaseAllows(context.Context) bool
	}); ok {
		return r.PodExecLeaseAllows(ctx)
	}
	return false
}

func runnerLeaseDisclosure(ctx context.Context, runner any) string {
	if r, ok := runner.(interface {
		PodExecLeaseDisclosure(context.Context) string
	}); ok {
		return r.PodExecLeaseDisclosure(ctx)
	}
	return ""
}

func runnerRevokeExecLeases(runner any, session string) {
	if r, ok := runner.(interface {
		RevokePodExecLeases(string) int
	}); ok {
		r.RevokePodExecLeases(session)
	}
}

func runnerRequiresPodExecApproval(ctx context.Context, runner any) bool {
	if r, ok := runner.(interface {
		PodExecRequiresApproval(context.Context) bool
	}); ok {
		return r.PodExecRequiresApproval(ctx)
	}
	return false
}

func (t *podExecTool) RequiresHumanApprovalPrepared(ctx context.Context, _ json.RawMessage) bool {
	return runnerRequiresPodExecApproval(ctx, t.runner)
}
func (t *podExecTool) AllowsPreparedAuto(ctx context.Context, _ json.RawMessage) bool {
	return runnerAllowsPreparedAuto(ctx, t.runner)
}
func (t *podExecTool) RevokeExecLeases(session string) { runnerRevokeExecLeases(t.runner, session) }

func (t *kubectlTool) RequiresHumanApprovalPrepared(ctx context.Context, input json.RawMessage) bool {
	args, e := ParseArgs(input, "command")
	if e != nil {
		return false
	}
	if _, matched, _ := cmdplan.ParsePodExec(args["command"]); !matched {
		return false
	}
	return runnerRequiresPodExecApproval(ctx, t.runner)
}
func (t *kubectlTool) AllowsPreparedAuto(ctx context.Context, input json.RawMessage) bool {
	args, e := ParseArgs(input, "command")
	if e != nil {
		return false
	}
	if _, matched, _ := cmdplan.ParsePodExec(args["command"]); !matched {
		return false
	}
	return runnerAllowsPreparedAuto(ctx, t.runner)
}
func (t *kubectlTool) RevokeExecLeases(session string) { runnerRevokeExecLeases(t.runner, session) }

func (t *podExecTool) PreparedApproval(ctx context.Context, input json.RawMessage) ApprovalPlan {
	if r, ok := t.runner.(interface {
		PreparedPodExec(context.Context) (cmdplan.PodExecRequest, bool)
	}); ok {
		if req, ok := r.PreparedPodExec(ctx); ok {
			return preparedPodExecApproval(ctx, t.runner, req)
		}
	}
	return t.PreviewApproval(input)
}
func (t *kubectlTool) PreparedApproval(ctx context.Context, input json.RawMessage) ApprovalPlan {
	if r, ok := t.runner.(interface {
		PreparedPodExec(context.Context) (cmdplan.PodExecRequest, bool)
	}); ok {
		if req, ok := r.PreparedPodExec(ctx); ok {
			return preparedPodExecApproval(ctx, t.runner, req)
		}
	}
	return t.PreviewApproval(input)
}

type PodExecRunner interface {
	PreparePodExec(context.Context, cmdplan.PodExecRequest, string, string) (context.Context, error)
	ApprovePodExec(context.Context) (context.Context, error)
	ExecPod(context.Context, cmdplan.PodExecRequest) (executor.Result, error)
}

func preparedPodExecApproval(ctx context.Context, runner any, req cmdplan.PodExecRequest) ApprovalPlan {
	plan := podExecApproval(req)
	status := "unknown"
	if r, ok := runner.(interface{ PodExecRBACStatus(context.Context) string }); ok {
		status = r.PodExecRBACStatus(ctx)
	}
	plan.Checks = []ApprovalCheck{{Name: "集群 RBAC", Status: status, Message: "审批前 pods/exec 预检；实际执行仍由 API Server 校验"}}
	if r, ok := runner.(interface {
		PodExecProofNotes(context.Context) []string
	}); ok {
		if notes := r.PodExecProofNotes(ctx); len(notes) > 0 {
			plan.Checks = append(plan.Checks, ApprovalCheck{Name: "目标隔离与路径证明", Status: "warning", Message: strings.Join(notes, "；")})
		}
	}
	if disclosure := runnerLeaseDisclosure(ctx, runner); disclosure != "" {
		plan.Checks = append(plan.Checks, ApprovalCheck{Name: "只读租约", Status: "warning", Message: disclosure})
	}
	return plan
}

type podExecTool struct{ runner PodExecRunner }

func NewPodExecTool(r PodExecRunner) Tool { return &podExecTool{r} }
func (t *podExecTool) Name() string       { return "exec_pod" }
func (t *podExecTool) Description() string {
	return "在绑定集群的明确 Pod/普通容器中执行非交互诊断。服务端按完整 argv 分三层：可证明只读自动执行——既有系统诊断白名单，以及 mysql/mariadb、psql、redis-cli 的单条只读语句（如 SELECT/SHOW/INFO/GET）；结构合法但只读性无法证明的逐次真人审批；写语句、多语句、密码参数、解释器、脚本、敏感路径、网络客户端与 argv 级危险原语硬拒绝。容器缺命令时中性告知并给替代。多容器须指定 container。"
}
func (t *podExecTool) SchemaMetadata() string {
	return "[POD DIAGNOSTIC][RISK: DEPENDS ON ARGV][APPROVAL REQUIRED FOR UNPROVEN DIAGNOSTICS]"
}
func (t *podExecTool) Availability(ctx context.Context) ToolAvailability {
	if r, ok := t.runner.(interface{ PodExecEnabled() bool }); ok && !r.PodExecEnabled() {
		return ToolAvailability{
			State:    AvailabilityDisabled,
			Reason:   "platform.exec_pod.enabled=false，本实例未开启 Pod exec 通道",
			Remedy:   "请管理员在配置中开启 agent.exec_pod.enabled 后重启服务；期间改用 get_logs/get_events/get_resource 等结构化只读工具",
			SetupURL: "docs/reference/V4配置入口.md",
		}
	}
	return ToolAvailability{State: AvailabilityEnabled}
}
func (t *podExecTool) InputSchema() any {
	return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"namespace": strProp("明确 namespace"), "pod": strProp("单个 Pod 名称"), "container": strProp("普通容器名称"), "argv": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": 64}, "timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 30}}, "required": []string{"namespace", "pod", "argv"}}
}
func (t *podExecTool) IsReadOnly(input json.RawMessage) bool {
	r, err := cmdplan.DecodePodExec(input)
	if err != nil {
		return false
	}
	if runner, ok := t.runner.(interface {
		PodExecAutoApproved(cmdplan.PodExecRequest) bool
	}); ok {
		return runner.PodExecAutoApproved(r)
	}
	return cmdplan.PodExecAutoReadOnly(r)
}
func (t *podExecTool) Risk(input json.RawMessage) model.RiskLevel {
	if t.IsReadOnly(input) {
		return model.RiskLow
	}
	return model.RiskHigh
}
func (t *podExecTool) RequiresHumanApproval(input json.RawMessage) bool { return !t.IsReadOnly(input) }
func (t *podExecTool) PrepareExecutionContext(ctx context.Context, input json.RawMessage, user, session string) (context.Context, error) {
	r, e := cmdplan.DecodePodExec(input)
	if e != nil {
		return ctx, e
	}
	return t.runner.PreparePodExec(ctx, r, user, session)
}
func (t *podExecTool) AuthorizeExecutionContext(ctx context.Context, _ json.RawMessage) (context.Context, error) {
	return t.runner.ApprovePodExec(ctx)
}
func (t *podExecTool) Execute(ctx context.Context, input json.RawMessage) (ToolResult, error) {
	r, e := cmdplan.DecodePodExec(input)
	if e != nil {
		return ExecutionError(e), nil
	}
	res, e := t.runner.ExecPod(ctx, r)
	return podExecResult(res, e), nil
}
func (t *podExecTool) PreviewApproval(input json.RawMessage) ApprovalPlan {
	r, e := cmdplan.DecodePodExec(input)
	if e != nil {
		return ApprovalPlan{Summary: e.Error()}
	}
	return podExecApproval(r)
}
func podExecApproval(r cmdplan.PodExecRequest) ApprovalPlan {
	summary := fmt.Sprintf("服务端无法将本次参数判为低风险，需逐次真人批准；超时 %d 秒；输出最多 64KiB。目标容器程序不由平台控制。", r.TimeoutSeconds)
	if proof, reason := cmdplan.PodExecReadOnlyProof(r); proof == cmdplan.PodExecProofUnprovable && reason != "" {
		summary = "只读证明未通过：" + reason + "；" + summary
	}
	return ApprovalPlan{Title: "容器诊断执行", Operation: "exec", Risk: string(model.RiskHigh), Target: ApprovalTarget{Namespace: r.Namespace, Kind: "Pod", Name: r.Pod}, Command: fmt.Sprintf("container=%s argv=%q", r.Container, r.Argv), Summary: summary}
}
func podExecResult(res executor.Result, err error) ToolResult {
	if err != nil {
		r := ExecutionError(err)
		if res.Command != "" {
			r.Data = res
			r.Text = err.Error()
		}
		return r
	}
	text := extractKubectlSummary(res)
	if res.LeaseID != "" {
		text += fmt.Sprintf("\n只读租约 %s：窗口内剩余 %d 次，同类只读诊断将自动执行；目标 Pod 重建、撤权、审批撤销或次数用尽即失效。", res.LeaseID, res.LeaseRemainingCalls)
	}
	return ToolResult{Text: text, Data: res, Truncated: res.Truncated}
}
func ExecutionError(err error) ToolResult {
	return ResultErrorWithCode(classifyToolError(err.Error()), err.Error())
}

func (t *kubectlTool) PrepareExecutionContext(ctx context.Context, input json.RawMessage, user, session string) (context.Context, error) {
	args, e := ParseArgs(input, "command")
	if e != nil {
		return ctx, e
	}
	r, matched, e := cmdplan.ParsePodExec(args["command"])
	if !matched {
		if runner, ok := t.runner.(interface {
			PrepareKubectl(context.Context, string) (context.Context, error)
		}); ok {
			return runner.PrepareKubectl(ctx, args["command"])
		}
		return ctx, nil
	}
	if e != nil {
		return ctx, e
	}
	runner, ok := t.runner.(PodExecRunner)
	if !ok {
		return ctx, fmt.Errorf("TOOL_UNAVAILABLE: Pod exec client is unavailable")
	}
	return runner.PreparePodExec(ctx, r, user, session)
}
func (t *kubectlTool) AuthorizeExecutionContext(ctx context.Context, input json.RawMessage) (context.Context, error) {
	args, e := ParseArgs(input, "command")
	if e != nil {
		return ctx, e
	}
	_, matched, _ := cmdplan.ParsePodExec(args["command"])
	if !matched {
		if runner, ok := t.runner.(interface {
			AuthorizeKubectl(context.Context, string) (context.Context, error)
		}); ok {
			return runner.AuthorizeKubectl(ctx, args["command"])
		}
		return ctx, nil
	}
	runner, ok := t.runner.(PodExecRunner)
	if !ok {
		return ctx, fmt.Errorf("TOOL_UNAVAILABLE: Pod exec client unavailable")
	}
	return runner.ApprovePodExec(ctx)
}
