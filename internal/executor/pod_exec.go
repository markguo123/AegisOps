package executor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/approval"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	utilexec "k8s.io/client-go/util/exec"
)

type ExecPodOptions struct {
	Enabled                  bool
	TimeoutSeconds           int
	MaxTimeoutSeconds        int
	MaxOutputBytes           int
	MaxConcurrentPerInstance int
	MaxConcurrentPerUser     int
	// AutoApproveDisabled 按二进制显式停用自动批准（V4 P1 §3.3）：
	// 命中的程序即使可证明只读也逐次真人审批。
	AutoApproveDisabled []string
}

func DefaultExecPodOptions() ExecPodOptions {
	return ExecPodOptions{Enabled: true, TimeoutSeconds: 15, MaxTimeoutSeconds: 30, MaxOutputBytes: 65536, MaxConcurrentPerInstance: 8, MaxConcurrentPerUser: 2}
}

type podExecKey struct{}

// DisablePodExec is an assembly-time switch shared by both tool entry points.
func (r *Runner) DisablePodExec() { r.execPod.Enabled = false }

type podExecPermit struct {
	runner        *Runner
	request       cmdplan.PodExecRequest
	digest        [32]byte
	requestDigest [32]byte
	snapshot      string
	approved      atomic.Bool
	used          atomic.Bool
	user, session string
	rbacStatus    string
	// notes 是审批卡片必须披露的证明结论（hostPath 挂载、路径规范化降级）。
	notes []string
	// forceApproval 表示只读性证明不完整（如容器缺 readlink），
	// 即使 argv 在白名单内也必须逐次真人审批。
	forceApproval bool
	// disclosureApproval 表示目标容器存在非敏感 hostPath 挂载（V4 P1 隔离分级）：
	// 不拒绝，但即使 argv 可证明只读也进入审批并逐项披露。
	disclosureApproval bool
	// lease 表示本次调用命中人工签发且仍有效的只读租约；
	// leaseHit 为 true 时不再要求逐次审批，但仍完整重跑只读证明与目标绑定。
	lease    *ReadOnlyGrant
	leaseHit bool
}

func execDigest(r cmdplan.PodExecRequest) [32]byte {
	b, _ := json.Marshal(r)
	return sha256.Sum256(append([]byte(cmdplan.PodExecPolicyVersion), b...))
}

// PreparePodExec captures a server-owned plan before human confirmation. It
// performs no remote command and grants no execution authority on its own.
func (r *Runner) PreparePodExec(ctx context.Context, req cmdplan.PodExecRequest, user, session string) (context.Context, error) {
	if err := ctx.Err(); err != nil {
		return ctx, err
	}
	if !r.execPod.Enabled {
		return ctx, fmt.Errorf("TOOL_UNAVAILABLE: EXEC_DISABLED")
	}
	if r.targetCheck != nil {
		if err := r.targetCheck(ctx); err != nil {
			return ctx, err
		}
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = r.execPod.TimeoutSeconds
	}
	req, err := cmdplan.NormalizePodExec(req)
	if err != nil {
		return ctx, err
	}
	if approval.IsDenied(r.denyOps, "kubectl exec "+req.Pod+" -n "+req.Namespace+" -- "+strings.Join(req.Argv, " ")) {
		return ctx, fmt.Errorf("POLICY_DENIED: deny_ops")
	}
	if req.TimeoutSeconds > r.execPod.MaxTimeoutSeconds {
		return ctx, fmt.Errorf("INVALID_ARGUMENT: exec timeout exceeds configured maximum")
	}
	if r.cs == nil || r.restConfig == nil {
		return ctx, fmt.Errorf("TOOL_UNAVAILABLE: Pod exec client is unavailable")
	}
	p, err := r.cs.CoreV1().Pods(req.Namespace).Get(ctx, req.Pod, metav1.GetOptions{})
	if err != nil {
		return ctx, err
	}
	if req.Container == "" {
		if len(p.Spec.Containers) != 1 {
			return ctx, fmt.Errorf("INVALID_ARGUMENT: CONTAINER_REQUIRED")
		}
		req.Container = p.Spec.Containers[0].Name
	}
	snapshot, disclosures, err := podExecSnapshot(p, req.Container)
	if err != nil {
		return ctx, err
	}
	recursive := req.Argv[0] == "du" || req.Argv[0] == "ls" && strings.Contains(strings.Join(req.Argv[1:], " "), "R")
	for _, arg := range req.Argv[1:] {
		if strings.HasPrefix(arg, "/") {
			if err := validatePodPath(p, req.Container, arg, recursive); err != nil {
				return ctx, err
			}
		}
	}
	// Positive/negative SAR is advisory; the actual exec request remains the RBAC boundary.
	allowed, e := r.CanI(ctx, "create", "", "pods/exec", req.Namespace, req.Pod)
	if e == nil && !allowed {
		// 权限变化使既有租约失效：下一次同类诊断必须重新审批。
		r.execLease.revokeTarget(req.Namespace, req.Pod)
		return ctx, fmt.Errorf("RBAC_DENIED: POD_EXEC_FORBIDDEN")
	}
	if session == "" {
		return ctx, fmt.Errorf("INVALID_ARGUMENT: exec requires a session identity")
	}
	if user == "" {
		user = "cli:" + session
	}
	// 证明先于审批（V4 P1 §3.3）：路径规范化在发起审批之前完成。
	// readlink -f 是服务端受控的只读探针；敏感路径无论规范化结果如何都已硬拒。
	// 容器缺 readlink 时降级到 APPROVAL 并在卡片明示，不再在用户批准后才失败。
	notes := append([]string(nil), disclosures...)
	forceApproval := false
	for _, arg := range req.Argv[1:] {
		if !strings.HasPrefix(arg, "/") {
			continue
		}
		proofCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, _, code, e := r.streamPodExec(proofCtx, req, []string{"readlink", "-f", arg}, 4096)
		cancel()
		resolved := strings.TrimSpace(out)
		if e != nil || code != 0 || resolved == "" {
			forceApproval = true
			notes = append(notes, "容器内 readlink 不可用：无法证明符号链接指向，路径按字面量校验；如需完整证明可改用预批准诊断镜像。")
			break
		}
		if err := validatePodPath(p, req.Container, resolved, recursive); err != nil {
			return ctx, err
		}
	}
	requestDigest := execDigest(req)
	planDigest := sha256.Sum256([]byte(fmt.Sprintf("%x\n%s\n%s\n%s\n%s\n%s", requestDigest, snapshot, user, session, r.kubeconfig, r.restConfig.Host)))
	permit := &podExecPermit{runner: r, request: req, digest: planDigest, requestDigest: requestDigest, snapshot: snapshot, user: user, session: session, notes: notes, forceApproval: forceApproval, disclosureApproval: len(disclosures) > 0}
	permit.rbacStatus = "unknown"
	if e == nil && allowed {
		permit.rbacStatus = "passed"
	}
	// 只读租约只在"结构合法但证明不了只读"时命中；目标 Pod UID/容器/快照、
	// 权限与次数在执行前仍会重新校验，命中不豁免任何硬拒绝。
	if leaseEligible(req) {
		if g, ok := r.execLease.lookup(session, user, r.targetID, req.Namespace, req.Pod, string(p.UID), req.Container, leaseProgram(req), snapshot, time.Now()); ok {
			permit.lease = &g
			permit.leaseHit = true
		}
	}
	return context.WithValue(ctx, podExecKey{}, permit), nil
}

// ApprovePodExec is called only by the Agent after consuming an explicit human
// confirmation. The unexported permit cannot originate in tool JSON or history.
func (r *Runner) ApprovePodExec(ctx context.Context) (context.Context, error) {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r || p.used.Load() || !p.approved.CompareAndSwap(false, true) {
		return ctx, fmt.Errorf("POLICY_DENIED: invalid exec confirmation")
	}
	return ctx, nil
}

// PreparedPodExec returns a copy for an accurate, non-authoritative approval preview.
func (r *Runner) PreparedPodExec(ctx context.Context) (cmdplan.PodExecRequest, bool) {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return cmdplan.PodExecRequest{}, false
	}
	req := p.request
	req.Argv = append([]string(nil), req.Argv...)
	return req, true
}

func (r *Runner) PodExecRBACStatus(ctx context.Context) string {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return "unknown"
	}
	return p.rbacStatus
}

// PodExecEnabled 供工具可用性声明（prerequisites）求值。
func (r *Runner) PodExecEnabled() bool { return r.execPod.Enabled }

// PodExecAutoApproved 是 AUTO 层的最终判定：白名单证明齐全且未被配置显式停用。
func (r *Runner) PodExecAutoApproved(req cmdplan.PodExecRequest) bool {
	if len(req.Argv) == 0 || !cmdplan.PodExecAutoReadOnly(req) {
		return false
	}
	base := path.Base(req.Argv[0])
	for _, b := range r.execPod.AutoApproveDisabled {
		if b == req.Argv[0] || b == base {
			return false
		}
	}
	return true
}

// PodExecRequiresApproval 报告准备后的许可是否仍需真人审批（含证明降级）。
// 命中有效只读租约时不再逐次审批；证明与目标绑定仍在执行前完整复核。
func (r *Runner) PodExecRequiresApproval(ctx context.Context) bool {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return false
	}
	if p.leaseHit {
		return false
	}
	return p.forceApproval || p.disclosureApproval || !r.PodExecAutoApproved(p.request)
}

// PodExecLeaseAllows 供 Agent 审批策略在准备阶段把"命中只读租约"降级为自动执行。
// 租约本身仍由执行器在每条命令上复核目标、权限、次数与硬拒绝。
func (r *Runner) PodExecLeaseAllows(ctx context.Context) bool {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	return ok && p.runner == r && p.leaseHit
}

// PodExecLeaseDisclosure 返回审批卡片必须披露的租约范围：
// 命中时说明剩余次数，未命中但本次批准将签发时说明目标/命令族/窗口/上限。
func (r *Runner) PodExecLeaseDisclosure(ctx context.Context) string {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return ""
	}
	if p.leaseHit && p.lease != nil {
		return fmt.Sprintf("命中人工签发的只读租约 %s：窗口内剩余 %d 次，程序族 %s；目标 Pod 重建、撤权、审批撤销或次数用尽即失效。", p.lease.ID, p.lease.RemainingCalls, p.lease.Program)
	}
	if !leaseEligible(p.request) || r.PodExecAutoApproved(p.request) {
		return ""
	}
	return fmt.Sprintf("批准后签发只读租约：目标 %s/%s 容器 %s，命令族 %s，有效期 %s、最多 %d 次、单次输出 ≤%dKiB；写命令、解释器、脚本、敏感路径与目标隔离失败永不适用；目标 Pod 重建、撤权或审批撤销即失效。",
		p.request.Namespace, p.request.Pod, p.request.Container, leaseProgram(p.request), r.execLease.ttl, r.execLease.maxCalls, r.execLease.maxOutputBytes/1024)
}

// RevokePodExecLeases 撤销某会话的全部只读租约（审批被拒绝或显式取消时调用）。
func (r *Runner) RevokePodExecLeases(session string) int {
	if session == "" {
		return 0
	}
	return r.execLease.revokeSession(session)
}

// PodExecProofNotes 返回审批卡片必须披露的证明结论副本。
func (r *Runner) PodExecProofNotes(ctx context.Context) []string {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return nil
	}
	return append([]string(nil), p.notes...)
}

// podExecSnapshot 绑定目标身份并做隔离分级（V4 P1 §3.3）：
// hostNetwork/hostPID/hostIPC/privileged 与敏感 hostPath → DENY；
// 其余 hostPath（如 /etc/localtime 单文件只读挂载）→ 审批并逐项披露。
func podExecSnapshot(p *corev1.Pod, container string) (string, []string, error) {
	if p.DeletionTimestamp != nil || p.Spec.HostPID || p.Spec.HostIPC || p.Spec.HostNetwork {
		return "", nil, fmt.Errorf("POLICY_DENIED: POD_ISOLATION_UNSUPPORTED")
	}
	found := false
	for _, c := range p.Spec.Containers {
		if c.Name == container {
			found = true
		}
		if c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged {
			return "", nil, fmt.Errorf("POLICY_DENIED: POD_ISOLATION_UNSUPPORTED")
		}
	}
	if !found {
		return "", nil, fmt.Errorf("INVALID_ARGUMENT: unknown regular container")
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range p.Spec.Volumes {
		volumes[v.Name] = v
	}
	var disclosures []string
	for _, c := range p.Spec.Containers {
		if c.Name != container {
			continue
		}
		for _, m := range c.VolumeMounts {
			v, ok := volumes[m.Name]
			if !ok || v.HostPath == nil {
				continue
			}
			if sensitiveHostPath(v.HostPath.Path) {
				return "", nil, fmt.Errorf("POLICY_DENIED: POD_ISOLATION_UNSUPPORTED: 敏感 hostPath 挂载 %s", v.HostPath.Path)
			}
			kind := string(corev1.HostPathUnset)
			if v.HostPath.Type != nil {
				kind = string(*v.HostPath.Type)
			}
			disclosures = append(disclosures, fmt.Sprintf("hostPath 挂载：%s → %s（readOnly=%v，type=%s）", v.HostPath.Path, m.MountPath, m.ReadOnly, kind))
		}
	}
	id := ""
	restarts := int32(0)
	for _, s := range p.Status.ContainerStatuses {
		if s.Name == container && s.State.Running != nil {
			id = s.ContainerID
			restarts = s.RestartCount
		}
	}
	if id == "" {
		return "", nil, fmt.Errorf("CONFLICT: CONTAINER_NOT_RUNNING")
	}
	b, _ := json.Marshal(struct {
		UID      string
		ID       string
		Restarts int32
		Spec     corev1.PodSpec
	}{string(p.UID), id, restarts, p.Spec})
	return fmt.Sprintf("%x", sha256.Sum256(b)), disclosures, nil
}

// sensitiveHostPath 判定宿主机挂载是否触及不可审批的敏感面：
// 宽系统根目录、凭据/Secret 路径、容器运行时 socket 与内核伪文件系统。
func sensitiveHostPath(p string) bool {
	clean := strings.ToLower(path.Clean(p))
	switch clean {
	case "/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64",
		"/opt", "/proc", "/root", "/run", "/sbin", "/srv", "/sys", "/usr", "/var":
		return true
	}
	for _, root := range []string{"/proc", "/sys", "/dev", "/var/run/secrets", "/run/secrets", "/var/secrets", "/etc/secrets", "/vault/secrets", "/var/lib/kubelet", "/etc/kubernetes"} {
		if cmdplan.PathUnder(clean, root) {
			return true
		}
	}
	for _, sock := range []string{"docker.sock", "containerd.sock", "crio.sock"} {
		if strings.HasSuffix(clean, sock) {
			return true
		}
	}
	return cmdplan.ValidateDiagnosticPath(clean) != nil
}

func validatePodPath(p *corev1.Pod, container, target string, recursive bool) error {
	if err := cmdplan.ValidateDiagnosticPath(target); err != nil {
		return err
	}
	if recursive {
		for _, sensitive := range []string{"/proc", "/sys", "/dev", "/var/run/secrets", "/run/secrets", "/var/secrets", "/etc/secrets", "/vault/secrets"} {
			if cmdplan.PathUnder(sensitive, path.Clean(target)) {
				return fmt.Errorf("POLICY_DENIED: recursive traversal includes a sensitive root")
			}
		}
	}
	sensitive := map[string]bool{}
	for _, v := range p.Spec.Volumes {
		if v.Secret != nil || v.Projected != nil || v.CSI != nil {
			sensitive[v.Name] = true
		}
	}
	for _, c := range p.Spec.Containers {
		if c.Name == container {
			for _, m := range c.VolumeMounts {
				if sensitive[m.Name] && (cmdplan.PathUnder(path.Clean(target), path.Clean(m.MountPath)) || recursive && cmdplan.PathUnder(path.Clean(m.MountPath), path.Clean(target))) {
					return fmt.Errorf("POLICY_DENIED: SENSITIVE_MOUNT")
				}
			}
		}
	}
	return nil
}

var podExecSlots = struct {
	sync.Mutex
	total    int
	users    map[string]int
	sessions map[string]bool
}{users: map[string]int{}, sessions: map[string]bool{}}

func (r *Runner) acquirePodExec(p *podExecPermit) (func(), error) {
	podExecSlots.Lock()
	defer podExecSlots.Unlock()
	if podExecSlots.total >= r.execPod.MaxConcurrentPerInstance || podExecSlots.users[p.user] >= r.execPod.MaxConcurrentPerUser || podExecSlots.sessions[p.session] {
		return nil, fmt.Errorf("EXECUTION_BUSY: Pod exec concurrency limit")
	}
	podExecSlots.total++
	podExecSlots.users[p.user]++
	podExecSlots.sessions[p.session] = true
	return func() {
		podExecSlots.Lock()
		defer podExecSlots.Unlock()
		podExecSlots.total--
		podExecSlots.users[p.user]--
		if podExecSlots.users[p.user] == 0 {
			delete(podExecSlots.users, p.user)
		}
		delete(podExecSlots.sessions, p.session)
	}, nil
}

// ExecPod requires a bound single-use plan and human consent for reviewed diagnostics.
func (r *Runner) ExecPod(ctx context.Context, req cmdplan.PodExecRequest) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if !r.execPod.Enabled {
		return Result{}, fmt.Errorf("TOOL_UNAVAILABLE: EXEC_DISABLED")
	}
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r || !p.approved.Load() && p.lease == nil && !r.PodExecAutoApproved(p.request) {
		return Result{}, fmt.Errorf("POLICY_DENIED: Pod exec requires a prepared permit and consent for reviewed diagnostics")
	}
	if p.forceApproval && !p.approved.Load() && p.lease == nil {
		return Result{}, fmt.Errorf("POLICY_DENIED: 只读性证明不完整（路径规范化不可用），本次诊断需要逐次真人审批")
	}
	if p.disclosureApproval && !p.approved.Load() && p.lease == nil {
		return Result{}, fmt.Errorf("POLICY_DENIED: 目标容器存在 hostPath 挂载，本次诊断需要逐次真人审批")
	}
	if req.Container == "" {
		req.Container = p.request.Container
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = r.execPod.TimeoutSeconds
	}
	req, err := cmdplan.NormalizePodExec(req)
	if err != nil {
		return Result{}, err
	}
	if execDigest(req) != p.requestDigest || !p.used.CompareAndSwap(false, true) {
		return Result{}, fmt.Errorf("CONFLICT: PLAN_CHANGED_OR_CONSUMED")
	}
	release, err := r.acquirePodExec(p)
	if err != nil {
		return Result{}, err
	}
	defer release()
	if r.targetCheck != nil {
		if err := r.targetCheck(ctx); err != nil {
			return Result{}, err
		}
	}
	pod, err := r.cs.CoreV1().Pods(req.Namespace).Get(ctx, req.Pod, metav1.GetOptions{})
	if err != nil {
		return Result{}, err
	}
	snapshot, _, err := podExecSnapshot(pod, req.Container)
	if err != nil {
		return Result{}, err
	}
	if snapshot != p.snapshot {
		return Result{}, fmt.Errorf("CONFLICT: POD_OR_CONTAINER_CHANGED")
	}
	maxOutputBytes := min(r.execPod.MaxOutputBytes, r.maxBytes)
	// 命中租约的调用在真正执行前扣减一次额度，并再次确认租约未被替换/撤销/过期。
	// 扣减放在目标与快照校验之后，避免目标已变化时白白消耗额度。
	var leased *ReadOnlyGrant
	if p.lease != nil {
		g, ok := r.execLease.consume(p.lease, time.Now())
		if !ok {
			return Result{}, fmt.Errorf("POLICY_DENIED: EXEC_LEASE_EXPIRED: 只读租约已失效（到期、次数用尽、目标变化或已撤销），本次诊断需要重新审批")
		}
		leased = &g
		maxOutputBytes = min(maxOutputBytes, g.MaxOutputBytes)
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
	defer cancel()
	// Resolve every explicit path before traversing it. Failure never falls back
	// to lexical checks; the helper is part of this exact approved diagnostic.
	// 证明阶段已确认 readlink 不可用时（forceApproval，已经真人审批），
	// 按字面量路径执行，不再重复必然失败的探针。
	argv := append([]string(nil), req.Argv...)
	if !p.forceApproval {
		for i := 1; i < len(argv); i++ {
			if !strings.HasPrefix(argv[i], "/") {
				continue
			}
			if err := validatePodPath(pod, req.Container, argv[i], (req.Argv[0] == "du" || req.Argv[0] == "ls" && strings.Contains(strings.Join(req.Argv[1:], " "), "R"))); err != nil {
				return Result{}, err
			}
			out, _, code, e := r.streamPodExec(runCtx, req, []string{"readlink", "-f", argv[i]}, 4096)
			if e != nil || code != 0 {
				return Result{}, fmt.Errorf("UNSUPPORTED: PATH_CANONICALIZATION_UNAVAILABLE")
			}
			resolved := strings.TrimSpace(out)
			if err := validatePodPath(pod, req.Container, resolved, (req.Argv[0] == "du" || req.Argv[0] == "ls" && strings.Contains(strings.Join(req.Argv[1:], " "), "R"))); err != nil {
				return Result{}, err
			}
			argv[i] = resolved
		}
	}
	started := time.Now()
	stdout, stderr, code, runErr := r.streamPodExec(runCtx, req, argv, maxOutputBytes)
	res := Result{Command: fmt.Sprintf("exec_pod %s/%s container=%s argv=%q", req.Namespace, req.Pod, req.Container, req.Argv), Stdout: redactor.Redact(stdout), Stderr: redactor.Redact(stderr), ExitCode: code, ExecutionLocation: "pod", DiagnosticRule: cmdplan.PodExecPolicyVersion + "/" + req.Argv[0]}
	res.PlanFingerprint = fmt.Sprintf("%x", p.digest)
	if leased != nil {
		res.LeaseID = leased.ID
		res.LeaseRemainingCalls = leased.RemainingCalls
	}
	res.PodTarget = &PodExecTarget{Namespace: req.Namespace, Pod: req.Pod, PodUID: string(pod.UID), Container: req.Container}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == req.Container {
			res.PodTarget.ContainerID = status.ContainerID
		}
	}
	res.DurationMs = time.Since(started).Milliseconds()
	if strings.Contains(stdout, "[TRUNCATED]") || strings.Contains(stderr, "[TRUNCATED]") {
		res.Truncated = true
	}
	if runCtx.Err() != nil {
		res.ExitCode = 124
		res.TimedOut = true
		return res, fmt.Errorf("TIMEOUT: Pod exec stream cancelled; remote termination is unconfirmed")
	}
	// 缺命令（exit 126/127）是能力边界，不是平台故障：中性告知 + 替代路径，
	// 不报红、不诱发同义重试（V4 P1 §3.3）。
	if runErr == nil && (code == 126 || code == 127) {
		return res, fmt.Errorf("UNSUPPORTED: EXEC_COMMAND_MISSING: 容器内没有 %s 这个命令（exit %d）。这不是平台故障；请改用容器内已有的工具，或使用平台预批准诊断镜像（netshoot/busybox/curl）在目标 namespace 另行验证。不要同义重试。", req.Argv[0], code)
	}
	// 人工批准且成功执行的"证明不了只读"诊断签发只读租约；命中租约的执行不再重复签发，
	// 失败的执行也不签发（避免把不可用目标固化成长期自动执行面）。
	if runErr == nil && code == 0 && p.lease == nil && p.approved.Load() && leaseEligible(p.request) {
		g := r.execLease.issue(&ReadOnlyGrant{
			Cluster:            r.targetID,
			Namespace:          req.Namespace,
			Pod:                req.Pod,
			PodUID:             string(pod.UID),
			Container:          req.Container,
			Snapshot:           snapshot,
			Program:            leaseProgram(req),
			PayloadRuleVersion: cmdplan.PodExecPolicyVersion,
			Approver:           p.user,
			Session:            p.session,
			User:               p.user,
		})
		res.LeaseID = g.ID
		res.LeaseRemainingCalls = g.RemainingCalls
	}
	return res, runErr
}

type execCapture struct {
	sync.Mutex
	remaining int
	truncated bool
}
type execOutput struct {
	shared *execCapture
	b      strings.Builder
}

func (w *execOutput) Write(b []byte) (int, error) {
	w.shared.Lock()
	defer w.shared.Unlock()
	n := len(b)
	take := min(n, w.shared.remaining)
	w.b.Write(b[:take])
	w.shared.remaining -= take
	if take < n {
		w.shared.truncated = true
	}
	return n, nil
}

func (r *Runner) streamPodExec(ctx context.Context, req cmdplan.PodExecRequest, argv []string, maxBytes int) (string, string, int, error) {
	if err := ctx.Err(); err != nil {
		return "", "", 1, err
	}
	if r.targetCheck != nil {
		if err := r.targetCheck(ctx); err != nil {
			return "", "", 1, err
		}
	}
	// A test seam injects the transport only; all approval and policy guards run.
	shared := &execCapture{remaining: maxBytes}
	out := &execOutput{shared: shared}
	errOut := &execOutput{shared: shared}
	var err error
	if r.podStream != nil {
		err = r.podStream(ctx, req, argv, out, errOut)
	} else {
		url := r.cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(req.Namespace).Name(req.Pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: req.Container, Command: argv, Stdout: true, Stderr: true, Stdin: false, TTY: false}, scheme.ParameterCodec).URL()
		var stream remotecommand.Executor
		transport, upgrader, transportErr := spdy.RoundTripperFor(r.restConfig)
		err = transportErr
		if err == nil {
			stream, err = remotecommand.NewSPDYExecutorRejectRedirects(transport, upgrader, http.MethodPost, url)
		}
		if err == nil {
			err = stream.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: out, Stderr: errOut})
		}
	}
	code := 0
	if err != nil {
		if exit, ok := err.(utilexec.ExitError); ok {
			code = exit.ExitStatus()
			err = nil
		} else {
			code = 1
		}
	}
	stdout, stderr := out.b.String(), errOut.b.String()
	if shared.truncated {
		stdout += "\n[TRUNCATED]"
	}
	return stdout, stderr, code, err
}

var _ io.Writer = (*execOutput)(nil)
