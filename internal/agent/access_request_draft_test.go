package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func TestRequestDraftOnlyUsesExplicitCurrentUserFields(t *testing.T) {
	a := New(Options{Tools: tools.NewRegistry(), Session: &session.Session{ID: "g", Mode: session.ModeGeneral, UserID: "u"}})
	a.turn = &session.Turn{Input: "请准备权限申请\n集群：用户提供的名称\nNamespace: orders\n应用：payments"}
	result := a.executeTool(context.Background(), call("draft", "prepare_access_request", `{"clusterName":"用户提供的名称","namespace":"orders","application":"payments"}`), false, nil)
	if result.ErrorCode != "" || !strings.Contains(result.Text, "尚未提交") {
		t.Fatalf("valid draft: %+v", result)
	}
	for _, args := range []string{`{"clusterName":"inferred-target"}`, `{"clusterId":"internal-target"}`, `{"capabilities":["exec"]}`, `{"reason":"copied chat"}`} {
		r := a.executeTool(context.Background(), call("draft", "prepare_access_request", args), false, nil)
		if r.ErrorCode != tools.ErrorInvalidArgument {
			t.Fatalf("accepted inferred or privileged draft: %+v", r)
		}
	}
	a.turn.Input = "日志如下\n```yaml\n集群：log-target\n```\n> Namespace: orders"
	for _, args := range []string{`{"clusterName":"log-target"}`, `{"namespace":"orders"}`} {
		r := a.executeTool(context.Background(), call("draft", "prepare_access_request", args), false, nil)
		if r.ErrorCode != tools.ErrorInvalidArgument {
			t.Fatalf("copied untrusted evidence: %+v", r)
		}
	}
}

func TestRequestDraftNameCannotSubstituteAnExecutionTool(t *testing.T) {
	reg := tools.NewRegistry()
	a := New(Options{Tools: reg, Session: &session.Session{ID: "g", Mode: session.ModeGeneral, UserID: "u"}})
	a.turn = &session.Turn{Input: "申请权限"}
	a.Tools.Remove("prepare_access_request")
	count := 0
	if err := a.Tools.Register(&stubTool{name: "prepare_access_request", executed: &count}); err != nil {
		t.Fatal(err)
	}
	r := a.executeTool(context.Background(), call("draft", "prepare_access_request", `{}`), true, nil)
	if count != 0 || r.ErrorCode != tools.ErrorPolicyDenied {
		t.Fatalf("name substitution executed: count=%d result=%+v", count, r)
	}
}

func TestDisabledRequestDraftIsAbsentFromToolsAndShim(t *testing.T) {
	a := New(Options{Tools: tools.NewRegistry(), Session: &session.Session{ID: "g", Mode: session.ModeGeneral, UserID: "u"}, DisableAccessRequestDraft: true})
	if _, ok := a.Tools.Lookup("prepare_access_request"); ok {
		t.Fatal("disabled helper was registered")
	}
	if strings.Contains(a.systemPromptFor("shim"), "prepare_access_request") {
		t.Fatal("disabled helper still advertised")
	}
}

func TestGeneralAdvertisesOnlyReviewedLocalHelpers(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(&stubTool{name: "cluster_probe"}); err != nil {
		t.Fatal(err)
	}
	a := New(Options{Tools: reg, Session: &session.Session{ID: "g", Mode: session.ModeGeneral, UserID: "u"}})
	found := false
	for _, spec := range a.visibleSpecs() {
		if spec.Name == "prepare_access_request" {
			found = true
		}
		if !generalAllowedTool(spec.Name) {
			t.Fatalf("unreviewed schema exposed: %s", spec.Name)
		}
	}
	if !found || !strings.Contains(a.systemPromptFor("shim"), "prepare_access_request") {
		t.Fatal("request draft helper missing from model-visible tools")
	}
}
