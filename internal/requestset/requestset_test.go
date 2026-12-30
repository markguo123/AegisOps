package requestset

import (
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
)

func derive(t *testing.T, command, defaultNamespace string) (Set, string) {
	t.Helper()
	analysis := cmdplan.Analyze(command)
	if !analysis.ProvablyReadOnly {
		t.Fatalf("命令未被证明只读: %q reason=%q", command, analysis.Reason)
	}
	set, canonical, err := Derive(analysis, defaultNamespace)
	if err != nil {
		t.Fatalf("Derive(%q) 失败: %v", command, err)
	}
	return set, canonical
}

func findPrimary(t *testing.T, set Set, resource, name string) Rule {
	t.Helper()
	for _, rule := range set.Requests {
		if rule.Purpose == PurposePrimary && rule.Resource == resource && rule.Name == name {
			return rule
		}
	}
	t.Fatalf("请求集缺少 primary 规则 %s/%s: %+v", resource, name, set.Requests)
	return Rule{}
}

func TestDeriveListFreezesPaginationAndDiscovery(t *testing.T) {
	set, canonical := derive(t, "kubectl get pods -n prod", "")
	rule := findPrimary(t, set, "pods", "")
	if rule.Verb != "list" || rule.Scope != ScopeNamespace || rule.Namespace != "prod" {
		t.Fatalf("列表规则不符合预期: %+v", rule)
	}
	if rule.Limit != MaxPageSize || rule.ChunkSize != MaxPageSize {
		t.Fatalf("列表规则必须冻结分页上限: %+v", rule)
	}
	if !strings.Contains(canonical, "--chunk-size=500") {
		t.Fatalf("规范命令必须显式携带分页参数: %q", canonical)
	}
	if !strings.Contains(canonical, "-n prod") {
		t.Fatalf("规范命令必须显式携带 namespace: %q", canonical)
	}
	paths := map[string]bool{}
	for _, candidate := range set.Requests {
		if candidate.Purpose == PurposeDiscovery {
			paths[candidate.Path] = true
			if candidate.Path == "/" || strings.Contains(candidate.Path, "?") || strings.HasPrefix(candidate.Path, "/openapi") {
				t.Fatalf("发现规则路径非法: %q", candidate.Path)
			}
		}
	}
	for _, want := range []string{"/api", "/apis", "/version", "/api/v1"} {
		if !paths[want] {
			t.Fatalf("缺少发现规则 %q: %v", want, paths)
		}
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("请求集应通过校验: %v", err)
	}
}

func TestDeriveInjectsDefaultNamespace(t *testing.T) {
	set, canonical := derive(t, "kubectl get deployment web", "demo")
	rule := findPrimary(t, set, "deployments", "web")
	if rule.Scope != ScopeNamespace || rule.Namespace != "demo" || rule.Verb != "get" || rule.Group != "apps" {
		t.Fatalf("具名读取规则不符合预期: %+v", rule)
	}
	if !strings.Contains(canonical, "-n demo") {
		t.Fatalf("规范命令必须冻结推导出的 namespace: %q", canonical)
	}
	// 用冻结命令重新推导必须得到同一请求集（Worker 侧复核口径）。
	reSet, reCanonical := derive(t, canonical, "")
	if reCanonical != canonical {
		t.Fatalf("规范命令应可幂等重推导: %q != %q", reCanonical, canonical)
	}
	first, err := set.Digest()
	if err != nil {
		t.Fatal(err)
	}
	second, err := reSet.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("重推导摘要必须一致: %s != %s", first, second)
	}
}

func TestDeriveLogsSubresource(t *testing.T) {
	set, _ := derive(t, "kubectl logs web-0 -n prod", "")
	rule := findPrimary(t, set, "pods", "web-0")
	if rule.Subresource != "log" || rule.Verb != "get" || rule.Namespace != "prod" {
		t.Fatalf("logs 规则不符合预期: %+v", rule)
	}
}

func TestDeriveMultiKindSharesNamespace(t *testing.T) {
	set, _ := derive(t, "kubectl get pods,svc -n prod", "")
	findPrimary(t, set, "pods", "")
	findPrimary(t, set, "services", "")
	if len(set.Requests) < 2 {
		t.Fatalf("多资源读取应生成多条规则: %+v", set.Requests)
	}
}

func TestDeriveRejectsUnboundedConstructs(t *testing.T) {
	cases := []struct {
		command string
		reason  string
	}{
		{"kubectl get secrets -n prod", "Secret"},
		{"kubectl describe pod -n prod", "not bounded"},
		{"kubectl get pods --subresource=status -n prod", "--subresource"},
		{"kubectl get pods,nodes -n prod", "集群级"},
		{"kubectl get pods", "namespace"},
		{"kubectl get widgets -n prod", "受信目录"},
		{"kubectl top pods -n prod", "隐式请求"},
		{"kubectl version", "primary"},
		{"kubectl logs web-0 --tail=10 -n prod", ""},
	}
	for _, tc := range cases {
		analysis := cmdplan.Analyze(tc.command)
		if !analysis.ProvablyReadOnly {
			continue // 命令分析阶段已拒绝，等价于不具备请求集。
		}
		_, _, err := Derive(analysis, "")
		if tc.reason == "" {
			if err != nil {
				t.Fatalf("%q 应被允许: %v", tc.command, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%q 应被拒绝", tc.command)
		}
		if !strings.Contains(err.Error(), tc.reason) {
			t.Fatalf("%q 拒绝原因应包含 %q: %v", tc.command, tc.reason, err)
		}
	}
}

func TestDeriveRejectsPureDiscovery(t *testing.T) {
	// 纯发现租约不授予业务读取，version 这类只读元数据命令不能单独成租约。
	analysis := cmdplan.Analyze("kubectl version")
	if _, _, err := Derive(analysis, ""); err == nil {
		t.Fatal("纯发现请求集必须被拒绝")
	}
}

func TestFindMatchesFrozenRules(t *testing.T) {
	set, _ := derive(t, "kubectl get pods -n prod -l app=web", "")
	req := Request{Method: "GET", Group: "", Version: "v1", Resource: "pods", Verb: "list", Namespace: "prod", LabelSelector: "app=web", Limit: MaxPageSize}
	if set.Find(req) == nil {
		t.Fatalf("选择器一致的列表请求应命中规则: %+v", req)
	}
	for _, bad := range []Request{
		{Method: "POST", Group: "", Version: "v1", Resource: "pods", Verb: "list", Namespace: "prod", LabelSelector: "app=web", Limit: MaxPageSize},
		{Method: "GET", Group: "", Version: "v1", Resource: "pods", Verb: "list", Namespace: "other", LabelSelector: "app=web", Limit: MaxPageSize},
		{Method: "GET", Group: "", Version: "v1", Resource: "pods", Verb: "list", Namespace: "prod", LabelSelector: "app=db", Limit: MaxPageSize},
		{Method: "GET", Group: "", Version: "v1", Resource: "pods", Verb: "list", Namespace: "prod", LabelSelector: "app=web"},
		{Method: "GET", Group: "", Version: "v1", Resource: "pods", Verb: "list", Namespace: "prod", LabelSelector: "app=web", Limit: MaxPageSize, Continue: "bad token/+="},
		{Method: "GET", Group: "", Version: "v1", Resource: "secrets", Verb: "list", Namespace: "prod", Limit: MaxPageSize},
	} {
		if set.Find(bad) != nil {
			t.Fatalf("不应命中规则: %+v", bad)
		}
	}
	if set.Find(Request{Method: "GET", Path: "/api"}) == nil {
		t.Fatal("精确发现路径应命中")
	}
	if set.Find(Request{Method: "GET", Path: "/api/", Resource: "pods"}) != nil {
		t.Fatal("带资源的请求不得命中发现规则")
	}
}

func TestRelatedRuleRequiresParentFacts(t *testing.T) {
	parent := Rule{ID: "primary.pod", Purpose: PurposePrimary, Version: "v1", Resource: "pods", Scope: ScopeNamespace, Namespace: "prod", Name: "web-0", Verb: "get"}
	events := Rule{ID: "related.events", Purpose: PurposeRelated, Version: "v1", Resource: "events", Scope: ScopeNamespace, Namespace: "prod", Verb: "list", FieldSelector: "involvedObject.uid=uid-1", Limit: MaxPageSize, ParentRuleID: parent.ID}
	set := Set{RequestSetVersion: Version, Requests: []Rule{parent, events}}
	if err := set.Validate(); err != nil {
		t.Fatalf("合法 related 规则应通过校验: %v", err)
	}
	base := Request{Method: "GET", Version: "v1", Resource: "events", Verb: "list", Namespace: "prod", FieldSelector: "involvedObject.uid=uid-1", Limit: MaxPageSize}
	if set.Find(base) != nil {
		t.Fatal("缺少父对象事实不得命中 related 规则")
	}
	base.ParentFacts = &ParentFacts{RuleID: parent.ID, UID: "uid-1", Name: "web-0", Namespace: "prod", Kind: "Pod"}
	if set.Find(base) == nil {
		t.Fatal("父对象事实一致的请求应命中 related 规则")
	}
	base.ParentFacts.UID = "uid-2"
	if set.Find(base) != nil {
		t.Fatal("父对象 UID 不一致不得命中")
	}
	broken := Set{RequestSetVersion: Version, Requests: []Rule{parent, {ID: "related.bad", Purpose: PurposeRelated, Version: "v1", Resource: "events", Scope: ScopeNamespace, Namespace: "prod", Verb: "list", Limit: MaxPageSize, ParentRuleID: "missing"}}}
	if err := broken.Validate(); err == nil {
		t.Fatal("parentRuleId 指向不存在的规则必须被拒绝")
	}
}

func TestDigestIsStableAcrossOrder(t *testing.T) {
	set, _ := derive(t, "kubectl get pods,svc -n prod", "")
	reversed := Set{RequestSetVersion: set.RequestSetVersion}
	for i := len(set.Requests) - 1; i >= 0; i-- {
		reversed.Requests = append(reversed.Requests, set.Requests[i])
	}
	first, err := set.Digest()
	if err != nil {
		t.Fatal(err)
	}
	second, err := reversed.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("摘要应与规则顺序无关: %s != %s", first, second)
	}
	if _, err := (Set{RequestSetVersion: 2, Requests: set.Requests}).Digest(); err != nil {
		t.Fatal(err)
	}
	if err := (Set{RequestSetVersion: 2, Requests: set.Requests}).Validate(); err == nil {
		t.Fatal("未知版本必须被拒绝且不降级")
	}
}
