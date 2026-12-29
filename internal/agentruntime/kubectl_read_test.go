package agentruntime

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type kubectlReadFixture struct {
	status  int
	code    string
	summary string
	propose func(t *testing.T, body kubectlReadProposal)
}

type kubectlReadProposal struct {
	Generation int64  `json:"claimGeneration"`
	ToolCallID string `json:"toolCallId"`
	Spec       struct {
		Name      string         `json:"toolName"`
		Version   string         `json:"toolVersion"`
		Arguments map[string]any `json:"arguments"`
	} `json:"executionSpec"`
}

// executeKubectlRead 装配最小 API 夹具，返回工具结果。
func executeKubectlRead(t *testing.T, fixture kubectlReadFixture, args string) tools.ToolResult {
	t.Helper()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/runs/run/executions":
			var proposal kubectlReadProposal
			if err := json.NewDecoder(r.Body).Decode(&proposal); err != nil || r.Method != http.MethodPost {
				t.Errorf("invalid proposal: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if fixture.propose != nil {
				fixture.propose(t, proposal)
			}
			if fixture.status != 0 {
				w.WriteHeader(fixture.status)
				_, _ = w.Write([]byte(`{"error":{"code":"` + fixture.code + `"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"executionId":"kubectl-read","status":"approved","specDigest":"bound"}}`))
		case "/internal/v1/runs/run/executions/kubectl-read":
			if fixture.status != 0 {
				w.WriteHeader(fixture.status)
				_, _ = w.Write([]byte(`{"error":{"code":"` + fixture.code + `"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"status":"succeeded","specDigest":"bound","revision":2,"result":{"summary":` + fixture.summary + `}}}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	client, err := controlclient.New(api.URL, api.Client())
	if err != nil {
		t.Fatal(err)
	}
	tool := kubectlReadTool{engine: &GeneralEngine{API: client}, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 5}}
	ctx := tools.WithToolCallID(t.Context(), "call-kubectl-read")
	result, err := tool.Execute(ctx, json.RawMessage(args))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return result
}

func TestKubectlReadToolFreezesCommandOnly(t *testing.T) {
	result := executeKubectlRead(t, kubectlReadFixture{
		summary: `{"confirmed":true,"exitCode":0,"stdout":"NAME  READY\napi   1/1\n","stderr":"","outputTruncated":false}`,
		propose: func(t *testing.T, body kubectlReadProposal) {
			t.Helper()
			if body.Generation != 5 || body.Spec.Name != "kubectl" || body.Spec.Version != "3" {
				t.Fatalf("unexpected proposal binding: %+v", body)
			}
			if len(body.Spec.Arguments) != 1 || body.Spec.Arguments["command"] != "kubectl -n prod get pods" {
				t.Fatalf("proposal must carry the command only: %+v", body.Spec.Arguments)
			}
			if !strings.Contains(body.ToolCallID, "kubectl-read.0") {
				t.Fatalf("unexpected tool call identity %q", body.ToolCallID)
			}
		},
	}, `{"command":"kubectl -n prod get pods"}`)
	if result.ErrorCode != "" || result.Truncated {
		t.Fatalf("unexpected failure result: %+v", result)
	}
	got, ok := result.Data.(executor.Result)
	if !ok || got.ExitCode != 0 || !strings.Contains(got.Stdout, "api") {
		t.Fatalf("unexpected terminal result: %+v", result.Data)
	}
	if !strings.Contains(result.Text, "退出码 0") {
		t.Fatalf("unexpected summary text: %q", result.Text)
	}
}

func TestKubectlReadToolNonZeroExitIsFailure(t *testing.T) {
	result := executeKubectlRead(t, kubectlReadFixture{
		summary: `{"confirmed":true,"exitCode":1,"stdout":"","stderr":"Error from server (NotFound)","outputTruncated":false}`,
	}, `{"command":"kubectl -n prod get pod missing"}`)
	got, ok := result.Data.(executor.Result)
	if !ok || got.ExitCode != 1 || !strings.Contains(got.Stderr, "NotFound") {
		t.Fatalf("non-zero exit must stay visible: %+v", result.Data)
	}
	if !strings.Contains(result.Text, "失败，退出码 1") {
		t.Fatalf("unexpected failure text: %q", result.Text)
	}
}

func TestKubectlReadToolProposalErrorMapping(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		status int
		code   string
		want   string
	}{
		{name: "policy denied", status: http.StatusForbidden, code: tools.ErrorPolicyDenied, want: tools.ErrorPolicyDenied},
		{name: "scope denied", status: http.StatusForbidden, code: tools.ErrorScopeDenied, want: tools.ErrorScopeDenied},
		{name: "tool failed", status: http.StatusInternalServerError, code: "TOOL_UNAVAILABLE", want: tools.ErrorToolFailed},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			result := executeKubectlRead(t, kubectlReadFixture{status: testCase.status, code: testCase.code}, `{"command":"kubectl -n prod get pods"}`)
			if result.ErrorCode != testCase.want {
				t.Fatalf("error code=%q want=%q (%+v)", result.ErrorCode, testCase.want, result)
			}
			if testCase.want == tools.ErrorPolicyDenied && !strings.Contains(result.Text, "未执行") {
				t.Fatalf("policy denial must state it was not executed: %q", result.Text)
			}
		})
	}
}

func TestKubectlReadToolRequiresToolCallIdentity(t *testing.T) {
	tool := kubectlReadTool{engine: &GeneralEngine{}, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 5}}
	result, err := tool.Execute(t.Context(), json.RawMessage(`{"command":"kubectl -n prod get pods"}`))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(result.Text, "未执行") {
		t.Fatalf("missing tool call identity must stop dispatch: %+v", result)
	}
}

func TestKubectlReadToolRejectsMalformedArguments(t *testing.T) {
	tool := kubectlReadTool{engine: &GeneralEngine{}, run: controlclient.RunClaim{RunID: "run", ClaimGeneration: 5}}
	for _, args := range []string{`{}`, `{"command":"   "}`, `{"command":"kubectl get pods","namespace":"prod"}`, `not-json`} {
		result, err := tool.Execute(tools.WithToolCallID(t.Context(), "call-kubectl-read"), json.RawMessage(args))
		if err != nil {
			t.Fatalf("execute %s: %v", args, err)
		}
		if result.ErrorCode != "" || !strings.Contains(result.Text, "无效") {
			t.Fatalf("arguments %s should be rejected before proposal: %+v", args, result)
		}
	}
}
