package cmdplan

// Diagnostic policy borrows the structured argv boundary and negative-case
// categories from robusta-dev/holmes-mcp-integrations (kubernetes-remediation).
// It is implemented against AegisOps' per-call human approval contract.
import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"
)

const PodExecPolicyVersion = "pod-diagnostics-v2"

// ArgvDigest is the single canonical encoding shared by the API lease minter,
// the Gateway exec proxy and its callers. Kubernetes carries the command as a
// JSON string array in the query, so the digest is SHA-256 over that encoding.
func ArgvDigest(argv []string) string {
	encoded, err := json.Marshal(argv)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

type PodExecRequest struct {
	Namespace      string   `json:"namespace"`
	Pod            string   `json:"pod"`
	Container      string   `json:"container,omitempty"`
	Argv           []string `json:"argv"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
}

var execIdentifier = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

func DecodePodExec(raw []byte) (PodExecRequest, error) {
	var r PodExecRequest
	if len(raw) > 8192 {
		return r, fmt.Errorf("INVALID_ARGUMENT: exec request exceeds 8KiB")
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, fmt.Errorf("INVALID_ARGUMENT: %v", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return r, fmt.Errorf("INVALID_ARGUMENT: expected one exec request")
	}
	return NormalizePodExec(r)
}

// 三层判定顺序（V4 P1 §3.3，借鉴 HolmesGPT bash/validation.py 的判定次序）：
// argv 级危险原语与明确写入/解释器/脚本/网络客户端硬拒（DENY）→
// 白名单 + 参数表证明只读（AUTO）→ 其余结构合法的 argv 逐次真人审批（APPROVAL）。
// 程序或参数不在自动集合内不构成拒绝理由； NormalizePodExec 返回 nil 即结构合法。
func NormalizePodExec(r PodExecRequest) (PodExecRequest, error) {
	for _, v := range []string{r.Namespace, r.Pod} {
		if len(v) > 253 || !execIdentifier.MatchString(v) {
			return r, fmt.Errorf("INVALID_ARGUMENT: explicit namespace and Pod name required")
		}
	}
	if r.Container != "" && (len(r.Container) > 63 || !execIdentifier.MatchString(r.Container)) {
		return r, fmt.Errorf("INVALID_ARGUMENT: invalid container")
	}
	if r.TimeoutSeconds < 0 || r.TimeoutSeconds > 30 {
		return r, fmt.Errorf("INVALID_ARGUMENT: timeout must be 1..30 seconds")
	}
	if len(r.Argv) == 0 || len(r.Argv) > 64 {
		return r, fmt.Errorf("INVALID_ARGUMENT: exec argv must contain 1..64 items")
	}
	r.Argv = append([]string(nil), r.Argv...)
	total := 0
	for _, v := range r.Argv {
		total += len(v)
		// Pod exec 全程受控 argv、不经过 shell，因此 argv 元素里的 shell 元字符
		// 没有展开语义。这里只拒绝控制字符与超长参数；命令语义由后续
		// 程序参数表与 payload 只读证明判定，避免误杀 SELECT * 这类合法只读查询。
		if len(v) > 2048 || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return r, fmt.Errorf("POLICY_DENIED: unsupported exec argument construct")
		}
	}
	if total > 8192 {
		return r, fmt.Errorf("INVALID_ARGUMENT: exec argv exceeds 8KiB")
	}
	args := r.Argv[1:]
	base := r.Argv[0]
	if strings.Contains(base, "/") {
		base = path.Base(base)
	}
	if denyPodExecProgram(base) {
		return r, fmt.Errorf("POLICY_DENIED: EXEC_COMMAND_FORBIDDEN: %s 属于解释器、脚本、写入、系统变更或网络客户端程序，不可通过审批放行", base)
	}
	if reason := denyPodExecPrimitives(base, args); reason != "" {
		return r, fmt.Errorf("POLICY_DENIED: EXEC_DANGEROUS_ARGUMENT: %s", reason)
	}
	// 数据库客户端按 payload 语法做只读证明；可证明写入或多语句在这里硬拒，
	// 证明不了的保持 APPROVAL 层。
	if proof, reason := PodExecReadOnlyProof(r); proof == PodExecProofDenied {
		return r, fmt.Errorf("POLICY_DENIED: EXEC_READONLY_DENIED: %s", reason)
	}
	// 未知程序的绝对路径参数同样做敏感路径硬拒；白名单程序沿用各自的参数表校验。
	if !knownPodExecProgram(r.Argv[0]) {
		for _, a := range args {
			if strings.HasPrefix(a, "/") {
				if err := ValidateDiagnosticPath(a); err != nil {
					return r, err
				}
			}
		}
	}
	// AUTO 证明由 PodExecAutoReadOnly 单独计算；这里只做规范化与路径硬校验。
	switch r.Argv[0] {
	case "hostname":
		if len(args) > 0 {
			return r, fmt.Errorf("POLICY_DENIED: EXEC_COMMAND_FORBIDDEN: hostname 带参数会修改主机名")
		}
	case "ps":
		if len(args) == 0 || strings.Join(args, " ") == "-e -o pid,ppid,comm" {
			r.Argv = []string{"ps", "-e", "-o", "pid,ppid,comm"}
		}
	case "ls", "stat", "df", "du":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				if err := ValidateDiagnosticPath(a); err != nil {
					return r, err
				}
			}
		}
	case "grep":
		positional := 0
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			positional++
			if positional > 1 && strings.HasPrefix(a, "/") {
				if err := ValidateDiagnosticPath(a); err != nil {
					return r, err
				}
			}
		}
	}
	// 结构合法但只读性无法证明 → APPROVAL 层（逐次真人审批），不是能力拒绝。
	return r, nil
}

func knownPodExecProgram(name string) bool {
	switch name {
	case "hostname", "uptime", "id", "pwd", "ps", "top", "nvidia-smi", "dmesg",
		"ss", "netstat", "ls", "stat", "df", "du", "grep":
		return true
	}
	return false
}

// denyPodExecProgram 是 DENY 层的程序目录：解释器、shell 包装器、网络客户端、
// 明确写入/系统变更程序、编辑器与包管理器。无论是否已获批准一律拒绝。
func denyPodExecProgram(base string) bool {
	switch base {
	case "sh", "bash", "zsh", "dash", "ash", "ksh", "csh", "tcsh", "fish",
		"python", "python2", "python3", "perl", "ruby", "node", "nodejs", "php",
		"lua", "luajit", "R", "Rscript", "julia", "tclsh", "expect",
		"awk", "gawk", "mawk", "sed",
		"busybox", "toybox", "env", "nohup", "timeout", "nice", "ionice",
		"chroot", "nsenter", "unshare", "su", "sudo", "doas",
		"watch", "script", "screen", "tmux", "xargs", "eval", "exec", "source",
		"ssh", "scp", "sftp", "telnet", "nc", "ncat", "netcat", "socat",
		"curl", "wget", "ftp", "rsync",
		"rm", "rmdir", "mv", "cp", "install", "mkdir", "mkfifo", "mknod",
		"touch", "chmod", "chown", "chgrp", "chattr", "ln", "unlink",
		"truncate", "shred", "tee", "dd",
		"kill", "pkill", "killall", "reboot", "shutdown", "halt", "poweroff",
		"mount", "umount", "swapon", "swapoff", "sysctl",
		"iptables", "ip6tables", "nft", "crontab", "at", "batch",
		"useradd", "usermod", "userdel", "groupadd", "passwd", "chpasswd",
		"vi", "vim", "nano", "ed", "emacs", "pico",
		"apt", "apt-get", "yum", "dnf", "apk", "pip", "pip3", "npm", "yarn",
		"gem", "cargo", "go", "rustc", "gcc", "cc", "g++", "make", "cmake",
		"gzip", "gunzip", "bzip2", "bunzip2", "xz", "zstd", "zip", "unzip":
		return true
	}
	for _, ext := range []string{".sh", ".bash", ".py", ".pl", ".rb", ".js", ".php", ".lua", ".ps1"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

// denyPodExecPrimitives 扫描 argv 级危险原语：即使程序本身可审批、
// 即使已获人工批准，命中即拒绝（V4 P1 §3.3）。
func denyPodExecPrimitives(base string, args []string) string {
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		switch base {
		case "find":
			switch name {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
				return "find " + name + " 会执行子命令或写文件"
			}
		case "sort":
			if name == "--compress-program" {
				return "sort --compress-program 会执行外部程序"
			}
		case "ss":
			if name == "-K" || name == "--kill" {
				return "ss -K 会强制关闭连接"
			}
		case "dmesg":
			switch name {
			case "-C", "-c", "--clear", "--read-clear":
				return "dmesg " + name + " 会清空内核环形缓冲区"
			}
		case "tar":
			if name == "--to-command" || name == "--use-compress-program" {
				return "tar " + name + " 会执行外部程序"
			}
			if name == "-x" || name == "--extract" || name == "--get" ||
				name == "-c" || name == "--create" || name == "-r" || name == "--append" ||
				name == "-u" || name == "--update" || name == "--delete" {
				return "tar " + name + " 会写入文件"
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "xcru") {
				return "tar 组合参数包含写入操作"
			}
		case "ip":
			switch name {
			case "set", "add", "del", "delete", "change", "replace", "flush", "append":
				return "ip " + name + " 会修改网络配置"
			}
		case "systemctl":
			if len(args) > 0 {
				switch args[0] {
				case "status", "show", "list-units", "list-unit-files", "is-active", "is-enabled", "cat":
				default:
					return "systemctl " + args[0] + " 不是只读子命令"
				}
			}
		}
	}
	return ""
}

func ValidateDiagnosticPath(p string) error {
	if !path.IsAbs(p) || strings.Contains(p, "\\") || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return fmt.Errorf("INVALID_ARGUMENT: diagnostic path must be absolute")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return fmt.Errorf("POLICY_DENIED: path traversal")
		}
	}
	clean := path.Clean(p)
	lower := strings.ToLower(clean)
	for _, root := range []string{"/proc", "/sys", "/dev", "/var/run/secrets", "/run/secrets", "/var/secrets", "/etc/secrets", "/vault/secrets"} {
		if PathUnder(lower, root) {
			return fmt.Errorf("POLICY_DENIED: SENSITIVE_PATH")
		}
	}
	for _, part := range strings.Split(lower, "/") {
		if part == ".kube" || part == ".ssh" || part == ".aws" || part == "gcloud" || part == ".env" || strings.Contains(part, "credential") || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") || strings.HasPrefix(part, "id_rsa") {
			return fmt.Errorf("POLICY_DENIED: SENSITIVE_PATH")
		}
	}
	return nil
}

func PathUnder(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimRight(root, "/")+"/")
}

// ParsePodExec uses the existing Bash AST, but accepts only one literal argv.
// matched reports an exec-shaped request even when invalid, preventing fallback.
func ParsePodExec(command string) (r PodExecRequest, matched bool, err error) {
	if len(command) > 8192 {
		return r, false, nil
	}
	f, e := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if e != nil || len(f.Stmts) != 1 {
		return r, false, nil
	}
	st := f.Stmts[0]
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return r, false, nil
	}
	var a []string
	for _, w := range call.Args {
		v, ok := literalWord(w, false)
		if !ok {
			return r, false, nil
		}
		a = append(a, v)
	}
	if a[0] != "kubectl" {
		return r, false, nil
	}
	for i := 1; i < len(a); i++ {
		v := a[i]
		if v == "-n" || v == "--namespace" {
			i++
			continue
		}
		if strings.HasPrefix(v, "--namespace=") {
			continue
		}
		matched = v == "exec"
		break
	}
	if !matched {
		return r, false, nil
	}
	bad := func() (PodExecRequest, bool, error) {
		return r, true, fmt.Errorf("UNSUPPORTED: exec requires a single literal kubectl exec POD -n NS [-c CONTAINER] -- COMMAND")
	}
	if len(st.Redirs) > 0 || st.Background || st.Negated || len(call.Assigns) > 0 {
		return bad()
	}
	seenVerb := false
	seenNS := false
	seenC := false
	for i := 1; i < len(a); i++ {
		v := a[i]
		if v == "exec" && !seenVerb {
			seenVerb = true
			continue
		}
		if v == "--" {
			if !seenVerb || r.Pod == "" {
				return bad()
			}
			r.Argv = a[i+1:]
			normalized, e := NormalizePodExec(r)
			return normalized, true, e
		}
		k, val, eq := strings.Cut(v, "=")
		if k == "-n" || k == "--namespace" || k == "-c" || k == "--container" {
			if !eq {
				i++
				if i >= len(a) {
					return bad()
				}
				val = a[i]
			}
			if k == "-n" || k == "--namespace" {
				if seenNS {
					return bad()
				}
				seenNS = true
				r.Namespace = val
			} else {
				if seenC {
					return bad()
				}
				seenC = true
				r.Container = val
			}
			continue
		}
		if strings.HasPrefix(v, "-") || !seenVerb || r.Pod != "" {
			return bad()
		}
		r.Pod = v
		if prefix, name, slash := strings.Cut(v, "/"); slash {
			if (prefix != "pod" && prefix != "pods") || strings.Contains(name, "/") {
				return bad()
			}
			r.Pod = name
		}
	}
	return bad()
}

// PodExecAutoReadOnly is computed from normalized argv, never from model input metadata.
func PodExecAutoReadOnly(r PodExecRequest) bool {
	if _, err := NormalizePodExec(r); err != nil {
		return false
	}
	if proof, _ := PodExecReadOnlyProof(r); proof == PodExecProofReadOnly {
		return true
	}
	switch r.Argv[0] {
	case "hostname", "uptime", "id", "pwd":
		return len(r.Argv) == 1
	case "ls":
		paths := 0
		for _, arg := range r.Argv[1:] {
			if !strings.HasPrefix(arg, "-") {
				paths++
			}
			if strings.HasPrefix(arg, "-") && arg != "--" && (strings.HasPrefix(arg, "--") || strings.Trim(arg[1:], "alhdFn") != "") {
				return false
			}
		}
		return paths == 1
	case "stat":
		return len(r.Argv) == 2 || len(r.Argv) == 3 && r.Argv[1] == "-L"
	case "df":
		h, k := false, false
		for _, arg := range r.Argv[1:] {
			if arg == "-h" {
				h = true
			}
			if arg == "-k" {
				k = true
			}
			if strings.HasPrefix(arg, "-") && arg != "-h" && arg != "-k" && arg != "--" {
				return false
			}
		}
		return !(h && k)
	case "ps":
		return strings.Join(r.Argv[1:], " ") == "-e -o pid,ppid,comm"
	case "top":
		return strings.Join(r.Argv[1:], " ") == "-b -n 1"
	case "nvidia-smi":
		return len(r.Argv) == 1 || len(r.Argv) == 2 && (r.Argv[1] == "-L" || r.Argv[1] == "-q")
	case "dmesg":
		return len(r.Argv) == 1
	case "ss", "netstat":
		return len(r.Argv) == 2 && (r.Argv[1] == "-s" || r.Argv[1] == "-lnt" || r.Argv[1] == "-lnu")
	}
	return false
}
