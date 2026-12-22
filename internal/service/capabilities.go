package service

import (
	"github.com/k8s-ai/k8s-ai/internal/agent"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/skills"
)

// usageGuard 从生效配置构造按用户计量的额度守卫。守卫必须跨回合共享：
// 每次 Chat 新建实例会让并发回合与自然日用量失去意义。
func (s *chatService) usageGuard(cfg *config.Config) *agent.UsageGuard {
	if cfg == nil || !cfg.Agent.Usage.Enabled {
		return nil
	}
	if s.usage != nil {
		return s.usage
	}
	limits := agent.UsageLimits{}
	if cfg != nil {
		limits = agent.UsageLimits{
			RequestsPerMinute: cfg.Agent.Usage.RequestsPerMinute,
			ConcurrentTurns:   cfg.Agent.Usage.ConcurrentTurns,
			TokenBudgetPerDay: cfg.Agent.Usage.TokenBudgetPerDay,
		}
	}
	return agent.NewUsageGuard(limits)
}

// capabilityFacts 把生效配置翻译成产品能力事实（V4.1.0 §3.2）。
// 只读公开配置项：不读取密钥、内部地址与未公开模块的开关细节，隐藏模块
// 由 agent 侧公开表统一筛掉，这里也不额外透传。
func (s *chatService) capabilityFacts(cfg *config.Config, mode string) agent.CapabilityFacts {
	facts := agent.CapabilityFacts{Mode: mode}
	if cfg == nil {
		return facts
	}
	facts.ModelEnabled = cfg.LLM.Enabled
	facts.CreateEnabled = cfg.Agent.Create.Enabled
	facts.ExecPodEnabled = cfg.Agent.ExecPod.Enabled
	facts.SecretReadEnabled = cfg.Agent.Secret.Access == config.SecretAccessReadOnDemand
	facts.SecretCreateEnabled = cfg.Agent.Secret.Access == config.SecretAccessReadOnDemand || cfg.Agent.Secret.Access == config.SecretAccessCreateOnly
	facts.MCPEnabled = cfg.MCP.Enabled
	facts.ApprovalRequired = cfg.Agent.RequireApproval
	facts.SkillCount = s.productSkillCount(mode)
	return facts
}

// productSkillCount 只统计随版本内置的排查方法（procedural Skill）。
// 通用对话没有 Skill 通道，恒为 0；结构化领域 YAML 不计入“排查方法”口径。
func (s *chatService) productSkillCount(mode string) int {
	if mode == "general" {
		return 0
	}
	count := 0
	for _, sk := range s.liveSkillRegistry().List() {
		if sk.Type == skills.TypeProcedural {
			count++
		}
	}
	return count
}
