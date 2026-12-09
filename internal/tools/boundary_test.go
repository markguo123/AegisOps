package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/authz"
)

func TestDestroyBoundaryStandardRefusal(t *testing.T) {
	scope := AccessScope{Policy: &authz.EffectiveAccess{ClusterID: "c", Rules: []authz.AccessRule{
		{ScopeType: authz.ScopeNamespace, Namespaces: []string{"team"}, ResourceProfile: "builtin_namespaced", Actions: []string{authz.ActionRead, authz.ActionOperate}},
	}}}
	for _, cmd := range []string{
		"kubectl delete pvc data -n team",
		"kubectl delete persistentvolumeclaim data -n team",
	} {
		in, _ := json.Marshal(map[string]string{"command": cmd})
		err := scope.Check("kubectl", in)
		if err == nil {
			t.Fatalf("%s 应被边界拒绝", cmd)
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "POLICY_DENIED:") {
			t.Fatalf("边界拒绝必须是 POLICY_DENIED: %s", msg)
		}
		for _, want := range []string{"命令未被执行", "不可恢复", "替代", "云平台管理员"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("标准话术缺少 %q: %s", want, msg)
			}
		}
		if class := ResultClass(Present(ResultErrorWithCode(classifyToolError(msg), msg))); class != ResultClassBoundary {
			t.Fatalf("class = %s", class)
		}
	}
}

func TestDestroyBoundaryNeedsScopeFirst(t *testing.T) {
	scope := AccessScope{Policy: &authz.EffectiveAccess{ClusterID: "c", Rules: []authz.AccessRule{
		{ScopeType: authz.ScopeNamespace, Namespaces: []string{"team"}, ResourceProfile: "builtin_namespaced", Actions: []string{authz.ActionRead}},
	}}}
	in, _ := json.Marshal(map[string]string{"command": "kubectl delete pvc data -n other"})
	err := scope.Check("kubectl", in)
	if err == nil || strings.Contains(err.Error(), "云平台管理员") {
		t.Fatalf("无该范围授权应是权限拒绝而不是边界话术: %v", err)
	}
}

func TestDestroyAllowedWithExplicitGrant(t *testing.T) {
	scope := AccessScope{Policy: &authz.EffectiveAccess{ClusterID: "c", Rules: []authz.AccessRule{
		{ScopeType: authz.ScopeNamespace, Namespaces: []string{"team"}, ResourceProfile: "builtin_namespaced", Actions: []string{authz.ActionRead, authz.ActionOperate, authz.ActionDestroy}},
	}}}
	in, _ := json.Marshal(map[string]string{"command": "kubectl delete pvc data -n team"})
	if err := scope.Check("kubectl", in); err != nil {
		t.Fatalf("显式 destroy 授权后应放行（仍逐次审批）: %v", err)
	}
}