package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Draft derives a reusable observation method from completed, scoped tool calls.
func (s *DiagnosticMemories) Draft(ctx context.Context, owner, sessionID, turnID string) (*DiagnosticMemory, error) {
	on, err := s.enabled(ctx)
	if err != nil {
		return nil, err
	}
	if !on {
		return nil, ErrMemoryDisabled
	}
	if s.grants == nil || sessionID == "" || turnID == "" {
		return nil, ErrInvalidMemory
	}
	source, err := s.store.Sessions().Get(ctx, sessionID)
	if err != nil || source.UserID != owner || source.Cluster == "" {
		return nil, store.ErrNotFound
	}
	if mode, err := source.PlatformMode(); err != nil || mode != session.ModeCluster {
		return nil, store.ErrNotFound
	}
	turn, err := s.store.Turns().Get(ctx, turnID)
	if err != nil || turn.UserID != owner || turn.SessionID != sessionID || turn.Status != session.TurnDone {
		return nil, store.ErrNotFound
	}
	steps, err := s.store.Steps().ListByTurn(ctx, turnID)
	if err != nil {
		return nil, err
	}
	draft := diagnosticMethod(steps)
	if draft == nil {
		return nil, nil
	}
	draft.ClusterID = source.Cluster
	draft.SourceSessionID = sessionID
	draft.SourceTurnID = turnID
	if !s.visible(ctx, owner, *draft) {
		return nil, nil
	}
	return draft, nil
}

func diagnosticMethod(steps []*session.Step) *DiagnosticMemory {
	var draft *DiagnosticMemory
	for _, step := range steps {
		if strings.Contains(strings.ToLower(step.Tool), "secret") {
			return nil
		}
		if step.Type != session.StepTool {
			continue
		}
		var target struct {
			Kind, Namespace, Name, Pod, Instance string
		}
		if json.Unmarshal([]byte(step.Params), &target) != nil {
			continue
		}
		if strings.EqualFold(target.Kind, "Secret") {
			return nil
		}
		if draft != nil || step.Status != session.StepDone ||
			len(validation.IsDNS1123Label(target.Namespace)) != 0 {
			continue
		}
		var method string
		switch step.Tool {
		case "get_resource":
			method = "使用资源状态和配置摘要核对目标对象，结合与原始症状匹配的观测继续验证。"
		case "diagnose_resource":
			method = "对明确的目标对象采集诊断信息，结合证据覆盖范围逐项核对症状。"
		case "get_logs":
			target.Name = target.Pod
			switch target.Instance {
			case "current":
				method = "按故障时间窗口查看当前容器日志，使用其他观测核对日志覆盖范围。"
			case "previous":
				method = "容器重启后查看上一实例的日志，结合容器状态和事件核对退出原因。"
			}
		}
		if method != "" && len(validation.IsDNS1123Subdomain(target.Name)) == 0 {
			draft = &DiagnosticMemory{Namespace: target.Namespace, Workload: target.Name, Text: method}
		}
	}
	return draft
}
