package cmdplan

// Diagnostic policy borrows the structured argv boundary and negative-case
// categories from robusta-dev/holmes-mcp-integrations (kubernetes-remediation).
// It is implemented against AegisOps' per-call human approval contract.
import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

// KubectlExecCommand renders a frozen exec request as the kubectl command line
// it stands for. It is display and audit text only: execution still goes
// through the structured request, and this string is never parsed back into
// execution input. Rendering from the frozen request (not from the model's
// original text) keeps the shown command equal to what is actually addressed.
func KubectlExecCommand(r PodExecRequest) string {
	var b strings.Builder
	b.WriteString("kubectl exec -n ")
	b.WriteString(ShellQuote(r.Namespace))
	b.WriteByte(' ')
	b.WriteString(ShellQuote(r.Pod))
	if r.Container != "" {
		b.WriteString(" -c ")
		b.WriteString(ShellQuote(r.Container))
	}
	b.WriteString(" --")
	for _, a := range r.Argv {
		b.WriteByte(' ')
		b.WriteString(ShellQuote(a))
	}
	return b.String()
}

// ShellQuote renders one argv word so that pasting the line into a POSIX shell
// reproduces the same word. Words outside the safe set are single-quoted.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./:=@%+,", c)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var execIdentifier = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// ValidateKubectlExecRequest checks the wire shape without classifying remote commands.
func ValidateKubectlExecRequest(r PodExecRequest) (PodExecRequest, error) {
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
	if len(r.Argv) == 0 || len(r.Argv) > 64 || r.Argv[0] == "" {
		return r, fmt.Errorf("INVALID_ARGUMENT: exec argv must contain 1..64 items")
	}
	r.Argv = append([]string(nil), r.Argv...)
	total := 0
	for _, v := range r.Argv {
		total += len(v)
		if len(v) > 2048 || strings.IndexFunc(v, unicode.IsControl) >= 0 {
			return r, fmt.Errorf("POLICY_DENIED: unsupported exec argument construct")
		}
	}
	if total > 8192 {
		return r, fmt.Errorf("INVALID_ARGUMENT: exec argv exceeds 8KiB")
	}
	return r, nil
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

// ParseKubectlExec parses the addressed Pod and literal remote argv.
// Callers must authorize and approve the frozen request.
func ParseKubectlExec(command string) (r PodExecRequest, matched bool, err error) {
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
			normalized, e := ValidateKubectlExecRequest(r)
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
