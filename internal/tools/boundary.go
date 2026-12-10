package tools

import (
	"fmt"

	"github.com/k8s-ai/k8s-ai/internal/authz"
)

// 数据销毁类边界目录（V4 方案 D4）。命中即 boundary 终态 + 标准话术，
// 不做工具试错；是否可执行只由 authz.ActionDestroy 授权决定，不是 feature flag。
var destroyBoundaryResources = map[string]bool{
	"persistentvolumeclaims": true,
	"persistentvolumes":      true,
	"namespaces":             true,
}

// destroyBoundaryRefusal 是边界拒绝的标准话术：不可执行原因 + 数据不可恢复风险
// + 不丢数据的替代 + 联系云平台管理员开通权限。
func destroyBoundaryRefusal(kind, namespace, name string) error {
	target := kind
	if namespace != "" {
		target += " -n " + namespace
	}
	if name != "" {
		target += " " + name
	}
	return fmt.Errorf("POLICY_DENIED: 平台边界——删除 %s 属于数据销毁类操作，当前账号在该范围没有 destroy 授权。"+
		"命令未被执行，也未提交或排队审批。"+
		"删除后数据不可恢复：PVC 删除会触发 PV 回收策略，可能连带删除底层存储卷；删除 namespace 会级联删除其中全部资源。"+
		"不丢数据的替代：先只读确认绑定关系与使用方（get/describe pvc、pv 与挂载它的 Pod），"+
		"再用最小范围变更恢复（如 patch storageClassName、扩容、滚动重启）。"+
		"确需删除请联系云平台管理员显式开通该范围的 destroy 授权；开通后仍逐次 CRITICAL 审批并在执行后验证。", target)
}

// destroyBoundaryCheck 区分越权与边界：没有该范围读取授权是权限拒绝（引导申请授权），
// 有授权但平台默认不开放销毁是边界拒绝（标准话术）。两者都不是执行错误。
func (s AccessScope) destroyBoundaryCheck(t authz.Target, kind, namespace, name string) error {
	err := s.Policy.Check(t)
	if err == nil {
		return nil
	}
	read := t
	read.Actions = []string{authz.ActionRead}
	if s.Policy.Check(read) != nil {
		return err
	}
	return destroyBoundaryRefusal(kind, namespace, name)
}