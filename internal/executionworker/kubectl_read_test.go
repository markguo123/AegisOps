package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/client-go/rest"
)

// deriveKubectlRead 复用 API 的推导逻辑，得到受控只读命令的规范文本与请求集。
func deriveKubectlRead(t *testing.T, command string) (requestset.Set, string) {
	t.Helper()
	analysis := cmdplan.Analyze(command)
	if !analysis.ProvablyReadOnly {
		t.Fatalf("command %q is not provably read-only", command)
	}
	set, canonical, err := requestset.Derive(analysis, "")
	if err != nil {
		t.Fatalf("derive %q: %v", command, err)
	}
	return set, canonical
}

func kubectlReadExecutionSpec(t *testing.T, target kubectlReadTarget, command string) store.ExecutionSpec {
	t.Helper()
	rawTarget, err := json.Marshal(target)
	if err != nil {
		t.Fatalf("marshal target: %v", err)
	}
	rawArguments, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatalf("marshal arguments: %v", err)
	}
	return store.ExecutionSpec{
		ExecutionID: "execution", TaskID: "task", RunID: "run", ToolCallID: "call", ActorID: "actor",
		ExecutorType: "cluster_tool", ToolName: KubectlToolName, ToolVersion: KubectlReadVersion,
		SpecDigest: "digest", CredentialVersion: "credential", Target: string(rawTarget), Arguments: string(rawArguments),
	}
}

func frozenKubectlReadExecutionSpec(t *testing.T, command string) (store.ExecutionSpec, requestset.Set) {
	t.Helper()
	set, canonical := deriveKubectlRead(t, command)
	spec := kubectlReadExecutionSpec(t, kubectlReadTarget{
		ClusterID: "prod", RequestSetVersion: set.RequestSetVersion, Requests: set.Requests,
	}, canonical)
	return spec, set
}

func TestDecodeKubectlRead(t *testing.T) {
	spec, set := frozenKubectlReadExecutionSpec(t, "kubectl -n prod get pods")
	read, err := decodeKubectlRead(spec)
	if err != nil {
		t.Fatalf("decode frozen spec: %v", err)
	}
	if read.command == "" || read.target.ClusterID != "prod" || read.target.RequestSetVersion != requestset.Version {
		t.Fatalf("unexpected decoded spec: %+v", read.target)
	}
	frozen, err := read.set.Digest()
	if err != nil {
		t.Fatalf("digest decoded set: %v", err)
	}
	expected, err := set.Digest()
	if err != nil || frozen != expected {
		t.Fatalf("decoded request set digest mismatch: %q != %q (%v)", frozen, expected, err)
	}
}

func TestDecodeKubectlReadRejectsTampering(t *testing.T) {
	base, set := frozenKubectlReadExecutionSpec(t, "kubectl -n prod get pods")
	baseRead, err := decodeKubectlRead(base)
	if err != nil {
		t.Fatalf("decode baseline: %v", err)
	}
	tamperedRuleSet := append([]requestset.Rule(nil), set.Requests...)
	tamperedRuleSet[0].Namespace = "dev"

	cases := []struct {
		name   string
		mutate func(*store.ExecutionSpec)
	}{
		{name: "version downgraded", mutate: func(spec *store.ExecutionSpec) { spec.ToolVersion = "2" }},
		{name: "request set empty", mutate: func(spec *store.ExecutionSpec) {
			spec.Target = `{"clusterId":"prod","requestSetVersion":1,"requests":[]}`
		}},
		{name: "request set version unknown", mutate: func(spec *store.ExecutionSpec) {
			spec.Target = `{"clusterId":"prod","requestSetVersion":9,"requests":[{"id":"x"}]}`
		}},
		{name: "command rewritten", mutate: func(spec *store.ExecutionSpec) {
			spec.Arguments = mustJSON(t, map[string]string{"command": "kubectl -n dev get pods --chunk-size=500"})
		}},
		{name: "write command", mutate: func(spec *store.ExecutionSpec) {
			spec.Arguments = mustJSON(t, map[string]string{"command": "kubectl -n prod delete pod api"})
		}},
		{name: "request rule rewritten", mutate: func(spec *store.ExecutionSpec) {
			spec.Target = mustJSON(t, kubectlReadTarget{ClusterID: "prod", RequestSetVersion: set.RequestSetVersion, Requests: tamperedRuleSet})
		}},
		{name: "command not frozen", mutate: func(spec *store.ExecutionSpec) {
			spec.Arguments = mustJSON(t, map[string]string{"command": baseRead.command + " --field-selector=status.phase=Running"})
		}},
		{name: "arguments not command only", mutate: func(spec *store.ExecutionSpec) {
			spec.Arguments = mustJSON(t, map[string]any{"command": baseRead.command, "namespace": "prod"})
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			spec := base
			testCase.mutate(&spec)
			if _, err := decodeKubectlRead(spec); !errors.Is(err, errUnsupportedClusterSpec) {
				t.Fatalf("expected unsupported spec, got %v", err)
			}
		})
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

type recordingAuthorizer struct {
	targets []authz.Target
	deny    int
	calls   int
}

func (authorizer *recordingAuthorizer) Authorize(_ context.Context, actor string, target authz.Target) error {
	authorizer.calls++
	authorizer.targets = append(authorizer.targets, target)
	if authorizer.deny > 0 && authorizer.calls >= authorizer.deny {
		return errors.New("SCOPE_DENIED: not authorized")
	}
	if actor != "actor" {
		return errors.New("SCOPE_DENIED: unexpected actor")
	}
	return nil
}

func TestAuthorizeKubectlRead(t *testing.T) {
	cases := []struct {
		name      string
		command   string
		namespace string
		scoped    bool
		resource  string
		sub       string
		action    string
	}{
		{name: "namespaced list", command: "kubectl -n prod get pods", namespace: "prod", resource: "/pods", action: authz.ActionRead},
		{name: "named get", command: "kubectl -n prod get pod api", namespace: "prod", resource: "/pods", action: authz.ActionRead},
		{name: "all namespaces", command: "kubectl get pods -A", namespace: "*", resource: "/pods", action: authz.ActionRead},
		{name: "cluster scoped", command: "kubectl get nodes", scoped: true, resource: "/nodes", action: authz.ActionRead},
		{name: "logs", command: "kubectl -n prod logs api", namespace: "prod", resource: "/pods", sub: "log", action: authz.ActionLogs},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			spec, _ := frozenKubectlReadExecutionSpec(t, testCase.command)
			read, err := decodeKubectlRead(spec)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			authorizer := &recordingAuthorizer{}
			if testCase.sub == "log" {
				if err := authorizeKubectlRead(context.Background(), authorizer, "actor", read); err == nil {
					t.Fatal("unbound v3 logs authorized")
				}
				return
			}
			if err := authorizeKubectlRead(context.Background(), authorizer, "actor", read); err != nil {
				t.Fatalf("authorize: %v", err)
			}
			if len(authorizer.targets) != 1 {
				t.Fatalf("expected one primary authorization, got %d", len(authorizer.targets))
			}
			target := authorizer.targets[0]
			if target.ClusterID != "prod" || target.Namespace != testCase.namespace || target.ClusterScoped != testCase.scoped ||
				target.Resource != testCase.resource || target.Subresource != testCase.sub ||
				len(target.Actions) != 1 || target.Actions[0] != testCase.action {
				t.Fatalf("unexpected authorization target: %+v", target)
			}
		})
	}
}

func TestAuthorizeKubectlReadDenied(t *testing.T) {
	spec, _ := frozenKubectlReadExecutionSpec(t, "kubectl -n prod get pods")
	read, err := decodeKubectlRead(spec)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if err := authorizeKubectlRead(context.Background(), &recordingAuthorizer{deny: 1}, "actor", read); err == nil {
		t.Fatal("expected authorization denial")
	}
	if err := authorizeKubectlRead(context.Background(), nil, "actor", read); err == nil {
		t.Fatal("expected missing authorizer to be rejected")
	}
}

func TestFrozenRequestCheck(t *testing.T) {
	set, _ := deriveKubectlRead(t, "kubectl -n prod get pods")
	check := frozenRequestCheck(set)
	accept := []string{
		"/api/v1/namespaces/prod/pods?limit=500",
		"/api/v1/namespaces/prod/pods?limit=500&continue=next",
		"/api/v1/namespaces/prod/pods?limit=500&timeout=30",
	}
	for _, uri := range accept {
		request, err := http.NewRequest(http.MethodGet, "https://gateway.test"+uri, nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		if err := check(request); err != nil {
			t.Fatalf("expected %s to be accepted: %v", uri, err)
		}
	}
	reject := []struct {
		name   string
		method string
		uri    string
	}{
		{name: "other namespace", method: http.MethodGet, uri: "/api/v1/namespaces/dev/pods?limit=500"},
		{name: "write method", method: http.MethodPost, uri: "/api/v1/namespaces/prod/pods"},
		{name: "unrelated resource", method: http.MethodGet, uri: "/api/v1/namespaces/prod/secrets"},
		{name: "oversized page", method: http.MethodGet, uri: "/api/v1/namespaces/prod/pods?limit=5000"},
	}
	for _, testCase := range reject {
		t.Run(testCase.name, func(t *testing.T) {
			request, err := http.NewRequest(testCase.method, "https://gateway.test"+testCase.uri, nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			if err := check(request); err == nil {
				t.Fatalf("expected %s %s to be rejected", testCase.method, testCase.uri)
			}
		})
	}
	if err := check(nil); err == nil {
		t.Fatal("expected nil request to be rejected")
	}
}

func TestFrozenRequestCheckNamedGet(t *testing.T) {
	set, _ := deriveKubectlRead(t, "kubectl -n prod get pod api")
	check := frozenRequestCheck(set)
	accepted, err := http.NewRequest(http.MethodGet, "https://gateway.test/api/v1/namespaces/prod/pods/api", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if err := check(accepted); err != nil {
		t.Fatalf("expected named get to be accepted: %v", err)
	}
	listed, err := http.NewRequest(http.MethodGet, "https://gateway.test/api/v1/namespaces/prod/pods?limit=500", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if err := check(listed); err == nil {
		t.Fatal("expected list request to be rejected for a named get")
	}
}
func TestReadSetTransportHeaders(t *testing.T) {
	var headers http.Header
	next := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		headers = request.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
	})
	transport := readSetTransport{next: next, permit: store.ExecutionPermit{
		TargetLeaseRef: "lease", ExecutionID: "execution", SpecDigest: "digest",
		ClaimGeneration: 3, PermitID: "permit", DispatchID: "dispatch",
	}}
	request, err := http.NewRequest(http.MethodGet, "https://gateway.test/api/v1/pods", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if _, err := transport.RoundTrip(request); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	want := map[string]string{
		"X-Aegisops-Lease-Id": "lease", "X-Aegisops-Execution-Id": "execution",
		"X-Aegisops-Spec-Digest": "digest", "X-Aegisops-Claim-Generation": "3",
		"X-Aegisops-Permit-Id": "permit", "X-Aegisops-Dispatch-Id": "dispatch",
		"X-Aegisops-Request-Set-Version": "1",
	}
	for key, value := range want {
		if got := headers.Get(key); got != value {
			t.Fatalf("%s = %q want %q", key, got, value)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestKubectlReadGatewayConfigRejectsInsecureOrigin(t *testing.T) {
	invalid := []*rest.Config{
		{Host: "http://gateway.test"},
		{Host: "https://user:pass@gateway.test"},
		{Host: "https://gateway.test/prefix"},
		{Host: "https://gateway.test/?query=1"},
		{Host: "https://gateway.test", TLSClientConfig: rest.TLSClientConfig{Insecure: true}},
	}
	for _, config := range invalid {
		dispatcher := ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) { return config, nil }}
		if _, err := dispatcher.kubectlReadGatewayConfig(context.Background(), DispatchRequest{}, "prod"); err == nil {
			t.Fatalf("expected insecure origin %q to be rejected", config.Host)
		}
	}
	valid := &rest.Config{Host: "https://gateway.test", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("ca")}}
	dispatcher := ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) { return valid, nil }}
	request := DispatchRequest{Permit: store.ExecutionPermit{PermitID: "permit"}}
	config, err := dispatcher.kubectlReadGatewayConfig(context.Background(), request, "prod")
	if err != nil {
		t.Fatalf("valid origin rejected: %v", err)
	}
	if config.Host != "https://gateway.test/gateway/v1/clusters/prod" || config.WrapTransport == nil {
		t.Fatalf("unexpected rewritten config: host=%q wrap=%v", config.Host, config.WrapTransport != nil)
	}
}

func TestDispatchKubectlReadRejectsInvalidPermit(t *testing.T) {
	spec, _ := frozenKubectlReadExecutionSpec(t, "kubectl -n prod get pods")
	claim := store.CanonicalExecutionClaim{ExecutionSpec: spec, Fence: store.ExecutionFence{ExecutionID: "execution", Generation: 1}}
	dispatcher := ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		t.Fatal("permit validation must run before gateway access")
		return nil, nil
	}}
	if _, err := dispatcher.Dispatch(context.Background(), DispatchRequest{Claim: claim, Permit: store.ExecutionPermit{ExecutionID: "execution", SpecDigest: "digest"}}); err == nil {
		t.Fatal("unconsumed permit must be rejected")
	}
}
