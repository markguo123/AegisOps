package model

import (
	"fmt"
	corev1 "k8s.io/api/core/v1"
)

// SummarizePod 提取 Pod 关键状态（容器状态/重启/条件），供 LLM 分析。
func SummarizePod(p *corev1.Pod) map[string]any {
	var references []map[string]string
	for _, container := range p.Spec.Containers {
		for _, env := range container.Env {
			if env.ValueFrom == nil {
				continue
			}
			if ref := env.ValueFrom.SecretKeyRef; ref != nil {
				references = append(references, map[string]string{"container": container.Name, "variable": env.Name, "kind": "Secret", "name": ref.Name, "key": ref.Key})
			}
			if ref := env.ValueFrom.ConfigMapKeyRef; ref != nil {
				references = append(references, map[string]string{"container": container.Name, "variable": env.Name, "kind": "ConfigMap", "name": ref.Name, "key": ref.Key})
			}
		}
	}
	ready := false
	for _, condition := range p.Status.Conditions {
		if condition.Type == corev1.PodReady {
			ready = condition.Status == corev1.ConditionTrue
		}
	}
	var totalRestarts int32
	containers := make([]map[string]any, 0, len(p.Status.ContainerStatuses))
	for _, cs := range p.Status.ContainerStatuses {
		totalRestarts += cs.RestartCount
		lastExit := int32(0)
		if lt := cs.LastTerminationState.Terminated; lt != nil {
			lastExit = lt.ExitCode
		}
		containers = append(containers, map[string]any{
			"name":         cs.Name,
			"ready":        cs.Ready,
			"restartCount": cs.RestartCount,
			"image":        cs.Image,
			"state":        containerState(cs.State),
			"lastState":    containerState(cs.LastTerminationState),
			"lastExitCode": lastExit,
		})
	}
	return map[string]any{
		"kind":            "Pod",
		"envReferences":   references,
		"uid":             string(p.UID),
		"resourceVersion": p.ResourceVersion,
		"ownerReferences": p.OwnerReferences,
		"ready":           ready,
		"namespace":       p.Namespace,
		"name":            p.Name,
		"phase":           p.Status.Phase,
		"nodeName":        p.Spec.NodeName,
		"podIP":           p.Status.PodIP,
		"startTime":       p.Status.StartTime,
		"restartCount":    totalRestarts,
		"containers":      containers,
		"conditions":      podConditions(p.Status.Conditions),
		"qosClass":        p.Status.QOSClass,
	}
}

func containerState(s corev1.ContainerState) string {
	switch {
	case s.Running != nil:
		return "running"
	case s.Waiting != nil:
		return "waiting:" + s.Waiting.Reason
	case s.Terminated != nil:
		return fmt.Sprintf("terminated:%s(exit=%d)", s.Terminated.Reason, s.Terminated.ExitCode)
	default:
		return "unknown"
	}
}

func podConditions(items []corev1.PodCondition) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, c := range items {
		out = append(out, map[string]any{"type": c.Type, "status": c.Status, "reason": c.Reason, "message": c.Message})
	}
	return out
}

// SummarizePodListItem returns bounded Pod metadata used in candidate lists.
func SummarizePodListItem(p corev1.Pod) map[string]any {
	var restarts int32
	ready := 0
	for _, cs := range p.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.Ready {
			ready++
		}
	}
	return map[string]any{
		"namespace": p.Namespace, "name": p.Name, "phase": p.Status.Phase, "nodeName": p.Spec.NodeName,
		"restartCount": restarts, "readyContainers": ready, "totalContainers": len(p.Status.ContainerStatuses),
	}
}
