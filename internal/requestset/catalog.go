package requestset

import (
	"strings"

	"k8s.io/apimachinery/pkg/fields"
)

// Entry 是受信目录里的一个原生资源定义。目录是静态的、版本固定的平台事实，
// 不在 API 进程中做集群发现：未知资源按能力边界拒绝，而不是临时查集群。
type Entry struct {
	Group    string
	Version  string
	Resource string
	Name     string
	Namespaced bool
}

// catalog 是最多只读资源别名集合。与 17 §2 的内置资源矩阵保持一致：
// 别名只在平台侧解析，模型只看到 kubectl。新增条目必须同时更新文档与测试。
var catalog = buildCatalog()

func buildCatalog() map[string]Entry {
	entries := []Entry{
		{Group: "", Version: "v1", Resource: "pods", Name: "Pod", Namespaced: true},
		{Group: "", Version: "v1", Resource: "services", Name: "Service", Namespaced: true},
		{Group: "", Version: "v1", Resource: "endpoints", Name: "Endpoints", Namespaced: true},
		{Group: "", Version: "v1", Resource: "events", Name: "Event", Namespaced: true},
		{Group: "", Version: "v1", Resource: "configmaps", Name: "ConfigMap", Namespaced: true},
		{Group: "", Version: "v1", Resource: "secrets", Name: "Secret", Namespaced: true},
		{Group: "", Version: "v1", Resource: "namespaces", Name: "Namespace", Namespaced: false},
		{Group: "", Version: "v1", Resource: "nodes", Name: "Node", Namespaced: false},
		{Group: "", Version: "v1", Resource: "persistentvolumes", Name: "PersistentVolume", Namespaced: false},
		{Group: "", Version: "v1", Resource: "persistentvolumeclaims", Name: "PersistentVolumeClaim", Namespaced: true},
		{Group: "", Version: "v1", Resource: "serviceaccounts", Name: "ServiceAccount", Namespaced: true},
		{Group: "", Version: "v1", Resource: "resourcequotas", Name: "ResourceQuota", Namespaced: true},
		{Group: "", Version: "v1", Resource: "limitranges", Name: "LimitRange", Namespaced: true},
		{Group: "apps", Version: "v1", Resource: "deployments", Name: "Deployment", Namespaced: true},
		{Group: "apps", Version: "v1", Resource: "replicasets", Name: "ReplicaSet", Namespaced: true},
		{Group: "apps", Version: "v1", Resource: "statefulsets", Name: "StatefulSet", Namespaced: true},
		{Group: "apps", Version: "v1", Resource: "daemonsets", Name: "DaemonSet", Namespaced: true},
		{Group: "batch", Version: "v1", Resource: "jobs", Name: "Job", Namespaced: true},
		{Group: "batch", Version: "v1", Resource: "cronjobs", Name: "CronJob", Namespaced: true},
		{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses", Name: "Ingress", Namespaced: true},
		{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies", Name: "NetworkPolicy", Namespaced: true},
		{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices", Name: "EndpointSlice", Namespaced: true},
		{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses", Name: "StorageClass", Namespaced: false},
		{Group: "autoscaling", Version: "v1", Resource: "horizontalpodautoscalers", Name: "HorizontalPodAutoscaler", Namespaced: true},
		{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets", Name: "PodDisruptionBudget", Namespaced: true},
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions", Name: "CustomResourceDefinition", Namespaced: false},
	}
	aliases := map[string][]string{
		"pods": {"pod", "po"}, "services": {"service", "svc"}, "endpoints": {"endpoint", "ep"},
		"events": {"event", "ev"}, "configmaps": {"configmap", "cm"}, "secrets": {"secret"},
		"namespaces": {"namespace", "ns"}, "nodes": {"node", "no"},
		"persistentvolumes": {"persistentvolume", "pv"}, "persistentvolumeclaims": {"persistentvolumeclaim", "pvc"},
		"serviceaccounts": {"serviceaccount", "sa"}, "resourcequotas": {"resourcequota", "quota"},
		"limitranges": {"limitrange", "limits"}, "deployments": {"deployment", "deploy"},
		"replicasets": {"replicaset", "rs"}, "statefulsets": {"statefulset", "sts"},
		"daemonsets": {"daemonset", "ds"}, "jobs": {"job"}, "cronjobs": {"cronjob", "cj"},
		"ingresses": {"ingress", "ing"}, "networkpolicies": {"networkpolicy", "netpol"},
		"endpointslices": {"endpointslice"}, "storageclasses": {"storageclass", "sc"},
		"horizontalpodautoscalers": {"horizontalpodautoscaler", "hpa"},
		"poddisruptionbudgets": {"poddisruptionbudget", "pdb"},
		"customresourcedefinitions": {"customresourcedefinition", "crd"},
	}
	out := map[string]Entry{}
	for _, entry := range entries {
		out[entry.Resource] = entry
		out[entry.Resource+"."+entry.Group] = entry
		for _, alias := range aliases[entry.Resource] {
			out[alias] = entry
		}
	}
	return out
}

// Lookup 解析受信目录中的资源别名。支持 pods、po、deploy、deployments.apps。
// 未知资源返回 false，由调用方按能力边界拒绝。
func Lookup(kind string) (Entry, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if entry, ok := catalog[kind]; ok {
		return entry, true
	}
	return Entry{}, false
}

// SupportedResources 返回目录中全部规范资源名（供文档与测试核对）。
func SupportedResources() []string {
	seen := map[string]bool{}
	var out []string
	for _, entry := range catalog {
		if seen[entry.Resource] {
			continue
		}
		seen[entry.Resource] = true
		out = append(out, entry.Resource)
	}
	return out
}

func parseFieldSelector(selector string) (fields.Selector, error) {
	return fields.ParseSelector(selector)
}
