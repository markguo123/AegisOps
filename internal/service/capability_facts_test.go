package service

import (
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/agent"
	"github.com/k8s-ai/k8s-ai/internal/config"
)

func TestUsageGuardFollowsEffectiveSwitch(t *testing.T) {
	cfg := &config.Config{}
	svc := &chatService{usage: agent.NewUsageGuard(agent.UsageLimits{ConcurrentTurns: 1})}
	if svc.usageGuard(cfg) != nil {
		t.Fatal("disabled switch must bypass the configured limit")
	}
	cfg.Agent.Usage.Enabled = true
	turn, err := svc.usageGuard(cfg).BeginTurn("user")
	if err != nil {
		t.Fatal(err)
	}
	defer turn.End()
	if _, err := svc.usageGuard(cfg).BeginTurn("user"); err == nil {
		t.Fatal("enabled switch must reuse the shared concurrency limit")
	}
	cfg.Agent.Usage.Enabled = false
	if svc.usageGuard(cfg) != nil {
		t.Fatal("disabling the switch must bypass an already occupied limit")
	}
}

// TestCapabilityFactsFollowConfig 锁住 service 层的能力事实来自生效配置，
// 而不是来自产品整体能力或前端声明。
func TestCapabilityFactsFollowConfig(t *testing.T) {
	cfg := &config.Config{}
	cfg.LLM.Enabled = true
	cfg.Agent.Create.Enabled = false
	cfg.Agent.ExecPod.Enabled = true
	cfg.Agent.Secret.Access = config.SecretAccessOff
	cfg.Agent.RequireApproval = true
	cfg.MCP.Enabled = true

	svc := &chatService{}
	facts := svc.capabilityFacts(cfg, "cluster")
	if !facts.ModelEnabled || facts.CreateEnabled || !facts.ExecPodEnabled {
		t.Fatalf("能力事实与配置不一致: %+v", facts)
	}
	if facts.SecretReadEnabled || facts.SecretCreateEnabled {
		t.Fatalf("secret off 时不应有 Secret 读写能力: %+v", facts)
	}
	if !facts.ApprovalRequired || !facts.MCPEnabled {
		t.Fatalf("审批与 MCP 事实未按配置读取: %+v", facts)
	}
	if facts.SkillCount == 0 {
		t.Fatal("集群对话应统计内置排查方法")
	}

	text := agent.RenderCapabilityFacts(facts)
	for _, want := range []string{
		"结构化资源创建：未启用",
		"Secret 按需读取未启用",
		"Secret 创建未启用",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("渲染能力缺少 %q", want)
		}
	}

	general := svc.capabilityFacts(cfg, "general")
	if general.SkillCount != 0 {
		t.Fatalf("通用对话不应统计排查技能: %d", general.SkillCount)
	}
	if len(general.PublicCapabilities()) != 2 {
		t.Fatalf("通用对话公开能力行数 = %d", len(general.PublicCapabilities()))
	}
}

// TestCapabilityFactsSecretModes 锁住 secret access 三个模式到能力面的映射。
func TestCapabilityFactsSecretModes(t *testing.T) {
	cases := []struct {
		access       string
		read, create bool
	}{
		{config.SecretAccessOff, false, false},
		{config.SecretAccessCreateOnly, false, true},
		{config.SecretAccessReadOnDemand, true, true},
	}
	for _, tc := range cases {
		cfg := &config.Config{}
		cfg.Agent.Secret.Access = tc.access
		facts := (&chatService{}).capabilityFacts(cfg, "cluster")
		if facts.SecretReadEnabled != tc.read || facts.SecretCreateEnabled != tc.create {
			t.Fatalf("%s => read=%v create=%v, want %v/%v",
				tc.access, facts.SecretReadEnabled, facts.SecretCreateEnabled, tc.read, tc.create)
		}
	}
}

// TestNewChatSharesUsageGuard 锁住额度守卫跨会话共享：每次 Chat 新建守卫会
// 让并发与自然日用量失效。
func TestNewChatSharesUsageGuard(t *testing.T) {
	cfg := &config.Config{}
	cfg.Agent.SessionDir = t.TempDir()
	cfg.Agent.Usage = config.UsageConfig{Enabled: true, RequestsPerMinute: 7, ConcurrentTurns: 2, TokenBudgetPerDay: 1000}
	svc, ok := NewChat(cfg, nil, nil, nil, nil).(*chatService)
	if !ok {
		t.Fatal("NewChat 应返回 *chatService")
	}
	if svc.usage == nil {
		t.Fatal("NewChat 必须创建额度守卫")
	}
	if got := svc.usage.Limits(); got.RequestsPerMinute != 7 || got.ConcurrentTurns != 2 || got.TokenBudgetPerDay != 1000 {
		t.Fatalf("额度未从配置装配: %+v", got)
	}
	if svc.usageGuard(cfg) != svc.usage {
		t.Fatal("同一 service 必须复用同一个额度守卫")
	}
}
