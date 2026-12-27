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
	TimeoutSeconds           int
	MaxTimeoutSeconds        int
	MaxOutputBytes           int
	MaxConcurrentPerInstance int
	MaxConcurrentPerUser     int
}

func DefaultExecPodOptions() ExecPodOptions {
	return ExecPodOptions{TimeoutSeconds: 15, MaxTimeoutSeconds: 30, MaxOutputBytes: 65536, MaxConcurrentPerInstance: 8, MaxConcurrentPerUser: 2}
}

type podExecKey struct{}

type podExecPermit struct {
	runner              *Runner
	request             cmdplan.PodExecRequest
	digest              [32]byte
	requestDigest       [32]byte
	snapshot            string
	podUID, containerID string
	approved            atomic.Bool
	used                atomic.Bool
	user, session       string
	rbacStatus          string
	// notes 是审批卡片必须披露的目标隔离信息。
	notes []string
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
	if r.targetCheck != nil {
		if err := r.targetCheck(ctx); err != nil {
			return ctx, err
		}
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = r.execPod.TimeoutSeconds
	}
	req, err := cmdplan.ValidateKubectlExecRequest(req)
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
	// Positive/negative SAR is advisory; the actual exec request remains the RBAC boundary.
	allowed, e := r.CanI(ctx, "create", "", "pods/exec", req.Namespace, req.Pod)
	if e == nil && !allowed {
		return ctx, fmt.Errorf("RBAC_DENIED: POD_EXEC_FORBIDDEN")
	}
	if session == "" {
		return ctx, fmt.Errorf("INVALID_ARGUMENT: exec requires a session identity")
	}
	if user == "" {
		user = "cli:" + session
	}
	requestDigest := execDigest(req)
	planDigest := sha256.Sum256([]byte(fmt.Sprintf("%x\n%s\n%s\n%s\n%s\n%s", requestDigest, snapshot, user, session, r.kubeconfig, r.restConfig.Host)))
	permit := &podExecPermit{runner: r, request: req, digest: planDigest, requestDigest: requestDigest, snapshot: snapshot, user: user, session: session, notes: disclosures}
	permit.podUID = string(p.UID)
	for _, status := range p.Status.ContainerStatuses {
		if status.Name == req.Container && status.State.Running != nil {
			permit.containerID = status.ContainerID
			break
		}
	}
	permit.rbacStatus = "unknown"
	if e == nil && allowed {
		permit.rbacStatus = "passed"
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

// PreparedPodExecBinding exposes only target identity from the trusted
// approval context. It does not approve or consume the executor's permit.
func PreparedPodExecBinding(ctx context.Context, actor, session string) (cmdplan.PodExecRequest, string, string, bool) {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.podUID == "" || p.containerID == "" || p.user != actor || p.session != session {
		return cmdplan.PodExecRequest{}, "", "", false
	}
	request := p.request
	request.Argv = append([]string(nil), request.Argv...)
	return request, p.podUID, p.containerID, true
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

func (r *Runner) PodExecRequiresApproval(ctx context.Context) bool {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return false
	}
	return true
}

// PodExecProofNotes 返回审批卡片必须披露的证明结论副本。
func (r *Runner) PodExecProofNotes(ctx context.Context) []string {
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r {
		return nil
	}
	return append([]string(nil), p.notes...)
}

// CheckPodExecIsolation verifies the current Pod with the same policy used
// during preparation. It does not issue a permit or run a command.
func CheckPodExecIsolation(pod *corev1.Pod, container string) (string, error) {
	if pod == nil {
		return "", fmt.Errorf("POLICY_DENIED: POD_ISOLATION_UNSUPPORTED")
	}
	snapshot, _, err := podExecSnapshot(pod, container)
	return snapshot, err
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
	p, ok := ctx.Value(podExecKey{}).(*podExecPermit)
	if !ok || p.runner != r || !p.approved.Load() {
		return Result{}, fmt.Errorf("POLICY_DENIED: kubectl exec requires a prepared permit and human approval")
	}
	if req.Container == "" {
		req.Container = p.request.Container
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = r.execPod.TimeoutSeconds
	}
	req, err := cmdplan.ValidateKubectlExecRequest(req)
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
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
	defer cancel()
	started := time.Now()
	stdout, stderr, code, runErr := r.streamPodExec(runCtx, req, req.Argv, maxOutputBytes)
	res := Result{Command: cmdplan.KubectlExecCommand(req), Stdout: redactor.Redact(stdout), Stderr: redactor.Redact(stderr), ExitCode: code, ExecutionLocation: "pod"}
	res.PlanFingerprint = fmt.Sprintf("%x", p.digest)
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
