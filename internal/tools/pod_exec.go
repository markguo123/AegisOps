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
func (t *kubectlTool) PreparedApproval(ctx context.Context, input json.RawMessage) ApprovalPlan {
	if r, ok := t.runner.(interface {
		PreparedPodExec(context.Context) (cmdplan.PodExecRequest, bool)
	}); ok {
		if req, ok := r.PreparedPodExec(ctx); ok {
			return preparedPodExecApproval(ctx, t.runner, req)
		}
	}
	plan := t.PreviewApproval(input)
	if runner, ok := t.runner.(interface {
		PreparedScale(context.Context) (executor.DeploymentScaleBinding, bool)
	}); ok {
		if scale, ok := runner.PreparedScale(ctx); ok {
			plan.Title, plan.Operation = "调整 Deployment 副本数", "scale"
			plan.Target = ApprovalTarget{Namespace: scale.Namespace, Group: "apps", Version: "v1", Kind: "Deployment", Name: scale.Name}
			plan.Summary = fmt.Sprintf("调整到 %d 个副本。目标发生变化后，本次批准将失效。", scale.Replicas)
		}
	}
	return plan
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
	return plan
}

func podExecApproval(r cmdplan.PodExecRequest) ApprovalPlan {
	summary := fmt.Sprintf("容器命令可能修改文件、读取容器凭据或影响业务。需逐次真人批准。超时 %d 秒。", r.TimeoutSeconds)
	return ApprovalPlan{Title: "容器诊断执行", Operation: "exec", Risk: string(model.RiskHigh), Target: ApprovalTarget{Namespace: r.Namespace, Kind: "Pod", Name: r.Pod}, Command: cmdplan.KubectlExecCommand(r), Summary: summary}
}
func ExecutionError(err error) ToolResult {
	return ResultErrorWithCode(classifyToolError(err.Error()), err.Error())
}

func (t *kubectlTool) PrepareExecutionContext(ctx context.Context, input json.RawMessage, user, session string) (context.Context, error) {
	args, e := ParseArgs(input, "command")
	if e != nil {
		return ctx, e
	}
	r, matched, e := cmdplan.ParseKubectlExec(args["command"])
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
	_, matched, _ := cmdplan.ParseKubectlExec(args["command"])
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
