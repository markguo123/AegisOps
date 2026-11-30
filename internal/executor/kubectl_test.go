package executor

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// writeKubectlScript 生成一个只回显/只执行 body 的可执行假 kubectl，替换 PATH 里的
// 真实 kubectl 用于单元测试。Windows 使用 .bat，其它平台（Linux CI）使用带 shebang
// 的 POSIX 脚本并设置执行位，保证同一套用例在本地与 GitHub Actions 上都能实际跑通。
func writeKubectlScript(t *testing.T, body string) string {
	t.Helper()
	name := "kubectl"
	if runtime.GOOS == "windows" {
		name = "kubectl.bat"
	}
	path := filepath.Join(t.TempDir(), name)
	var content string
	if runtime.GOOS == "windows" {
		content = "@echo off\r\n" + body + "\r\n"
	} else {
		content = "#!/bin/sh\n" + unixBody(body) + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// unixBody 把测试脚本里的 Windows 批处理语法转成等价的 POSIX sh：
// %* → $@、%VAR% → $VAR、exit /b N → exit N、ping 休眠 → sleep 2。
// 参数与路径本身在调用处已由 filepath.Join(t.TempDir(), …) 按平台生成。
func unixBody(windows string) string {
	s := strings.ReplaceAll(windows, "%*", "$@")
	s = strings.ReplaceAll(s, "exit /b ", "exit ")
	s = strings.ReplaceAll(s, "ping -n 5 127.0.0.1 >nul", "sleep 2")
	// %VAR% → $VAR：用函数替换避免 $ 在替换串里被当成引用（$$1 会输出字面 "$1"）。
	s = envVarRe.ReplaceAllStringFunc(s, func(m string) string {
		return "$" + m[1:len(m)-1] // 去掉两侧 %，保留变量名
	})
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// envVarRe 匹配 %VAR% 形式的批处理环境变量引用。
var envVarRe = regexp.MustCompile(`%([A-Za-z_][A-Za-z0-9_]*)%`)

// fakeKubectl 生成一个回显参数的可执行假 kubectl（Windows 用 .bat，其它平台用 sh 脚本）。
func fakeKubectl(t *testing.T, body string) string {
	t.Helper()
	return writeKubectlScript(t, body)
}

// TestUnixBody 锁定批处理→sh 的转换：%VAR% 必须变成 $VAR（不是字面 $1），
// 退出码/休眠/行尾同步转换。这条用例是 Linux CI 上 KUBECONFIG=en env 回归的护栏。
func TestUnixBody(t *testing.T) {
	cases := []struct{ in, want string }{
		{"echo ARGS:%*", "echo ARGS:$@"},
		{"echo KUBECONFIG=%KUBECONFIG%", "echo KUBECONFIG=$KUBECONFIG"},
		{"echo MODEL=[%AEGISOPS_TEST_MODEL_KEY%] KUBECONFIG=[%KUBECONFIG%]",
			"echo MODEL=[$AEGISOPS_TEST_MODEL_KEY] KUBECONFIG=[$KUBECONFIG]"},
		{"echo boom\r\nexit /b 3", "echo boom\nexit 3"},
		{"echo stream-marker\r\nping -n 5 127.0.0.1 >nul", "echo stream-marker\nsleep 2"},
	}
	for _, c := range cases {
		if got := unixBody(c.in); got != c.want {
			t.Errorf("unixBody(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRunKubectlSuccess(t *testing.T) {
	bin := fakeKubectl(t, "echo ARGS:%*")
	r := NewRunner(Options{KubectlBin: bin, MaxBytes: 4096})
	res, err := r.RunKubectl(context.Background(), "kubectl get pods -n default")
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ARGS:") || !strings.Contains(res.Stdout, "get pods -n default") {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunKubectlSetsKubeconfigEnv(t *testing.T) {
	bin := fakeKubectl(t, "echo KUBECONFIG=%KUBECONFIG%")
	r := NewRunner(Options{KubectlBin: bin, Kubeconfig: `C:\k8s\config.yaml`})
	res, err := r.RunKubectl(context.Background(), "kubectl get pods -n default")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Stdout, `KUBECONFIG=C:\k8s\config.yaml`) {
		t.Fatalf("kubectl 子进程未收到 KUBECONFIG: %q", res.Stdout)
	}
}

func TestRunKubectlNonZeroExit(t *testing.T) {
	bin := fakeKubectl(t, "echo boom\r\nexit /b 3")
	r := NewRunner(Options{KubectlBin: bin, MaxBytes: 4096})
	res, err := r.RunKubectl(context.Background(), "kubectl get pods")
	if err != nil {
		t.Fatal("非零退出码不应作为 Go error 返回")
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit code = %d", res.ExitCode)
	}
}

func TestRunKubectlRejectsInteractive(t *testing.T) {
	bin := fakeKubectl(t, "echo ok")
	r := NewRunner(Options{KubectlBin: bin})
	// 交互式命令仍被拒绝。
	if _, err := r.RunKubectl(context.Background(), "kubectl exec -it pod -- ls"); err == nil {
		t.Fatal("交互式 exec 应被拒绝")
	}
	if _, err := r.RunKubectl(context.Background(), "kubectl edit deployment/d"); err == nil {
		t.Fatal("交互式 edit 应被拒绝")
	}
}

func TestIsStreaming(t *testing.T) {
	cases := []struct {
		argv []string
		want bool
	}{
		{[]string{"kubectl", "logs", "-f", "pod"}, true},
		{[]string{"kubectl", "logs", "--follow", "pod"}, true},
		{[]string{"kubectl", "logs", "pod", "--tail=10"}, false},
		{[]string{"kubectl", "get", "pods", "-w"}, true},
		{[]string{"kubectl", "get", "pods", "--watch"}, true},
		{[]string{"kubectl", "get", "pods"}, false},
		{[]string{"kubectl", "describe", "pod", "x"}, false},
		{[]string{"kubectl"}, false},
	}
	for _, c := range cases {
		if got := IsStreaming(c.argv); got != c.want {
			t.Errorf("IsStreaming(%v) = %v, want %v", c.argv, got, c.want)
		}
	}
}

// streamingFakeKubectl 生成先输出一行标记再阻塞的假 kubectl，模拟 logs -f 持续输出。
// echo 标记后转入睡眠：Windows 用 ping 阻塞、其它平台用 sleep，均超过流式采样时长。
func streamingFakeKubectl(t *testing.T) string {
	t.Helper()
	return fakeKubectl(t, "echo stream-marker\r\nping -n 5 127.0.0.1 >nul")
}

func TestRunKubectlStreamingTimeout(t *testing.T) {
	bin := streamingFakeKubectl(t)
	r := NewRunner(Options{KubectlBin: bin, MaxBytes: 4096, StreamTimeout: 800 * time.Millisecond})
	res, err := r.RunKubectl(context.Background(), "kubectl logs -f pod -n default")
	if err != nil {
		t.Fatalf("流式超时不应返回错误: %v", err)
	}
	if !res.StreamTimeout {
		t.Fatal("流式超时应标记 StreamTimeout=true")
	}
	if !strings.Contains(res.Stdout, "stream-marker") {
		t.Fatalf("应捕获部分输出: %q", res.Stdout)
	}
}

func TestRunKubectlDenyOps(t *testing.T) {
	bin := fakeKubectl(t, "echo ok")
	r := NewRunner(Options{KubectlBin: bin, DenyOps: []string{"delete namespace"}})
	if _, err := r.RunKubectl(context.Background(), "kubectl delete namespace production"); err == nil {
		t.Fatal("deny_ops 应拦截")
	}
	if _, err := r.RunKubectl(context.Background(), "kubectl get namespaces"); err != nil {
		t.Fatalf("只读命令不应被拦截: %v", err)
	}
}

func TestRunKubectlForbidsSecretAccess(t *testing.T) {
	bin := fakeKubectl(t, "echo should-not-run")
	r := NewRunner(Options{KubectlBin: bin})
	for _, cmd := range []string{
		"kubectl get secret -n default",
		"kubectl get secret/db-password -o yaml",
		"kubectl describe secrets -n production",
		"kubectl get --raw /api/v1/namespaces/default/secrets/x",
	} {
		if _, err := r.RunKubectl(context.Background(), cmd); err == nil {
			t.Errorf("Secret 红线命令应被拒绝: %q", cmd)
		}
	}
}

func TestRunKubectlRedactsSensitiveOutput(t *testing.T) {
	// 注意：.bat 中 & 是命令分隔符，用空格分隔多个键值对。
	bin := fakeKubectl(t, "echo password=SuperSecret123 token=eyJhbGciOi.eyJzdWIi.SflKxwRJ")
	r := NewRunner(Options{KubectlBin: bin, MaxBytes: 4096})
	res, err := r.RunKubectl(context.Background(), "kubectl get pods -n default")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "SuperSecret123") || strings.Contains(res.Stdout, "eyJhbGciOi") {
		t.Fatalf("输出未脱敏: %q", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "[REDACTED]") {
		t.Fatalf("脱敏输出应含 [REDACTED]: %q", res.Stdout)
	}
}

func TestCappedBuffer(t *testing.T) {
	c := newCappedBuffer(10)
	_, _ = c.Write([]byte("0123456789"))
	_, _ = c.Write([]byte("abcdef"))
	if c.String() != "0123456789" || !c.truncated {
		t.Fatalf("buf=%q truncated=%v", c.String(), c.truncated)
	}
}
