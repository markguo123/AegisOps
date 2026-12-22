package service

import (
	"context"

	"github.com/k8s-ai/k8s-ai/internal/agent"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/llm"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

func (s *chatService) NewGeneralSession(id, userID, model string) (*session.Session, error) {
	return s.sessions.NewGeneralSession(id, userID, model)
}

// generalChat deliberately has no reader, executor, remote MCP, memory or
// platform Skill registry. New tools cannot enter this assembly implicitly.
// Product knowledge tools will be registered here only after explicit review.
func (s *chatService) generalChat(ctx context.Context, cfg *config.Config, selected string, sess *session.Session, req ChatRequest) (<-chan ChatEvent, error) {
	events := make(chan ChatEvent, 64)
	scope := &runScope{sessID: sess.ID}
	tracer := s.chatTracer(ctx, sess, scope)
	s.ensureFlow()
	var writer *chatWriter
	if s.flow != nil {
		writer = s.flow.Open(sess.ID)
	}
	runCtx, cancel := context.WithCancel(ctx)
	if writer != nil {
		writer.SetRunCancel(cancel)
	}
	client := s.llmFactory(llm.Options{
		Endpoint: cfg.LLM.Endpoint, APIKey: cfg.LLM.APIKey, Model: cfg.LLM.Model,
		Temperature: cfg.LLM.Temperature, MaxTokens: cfg.LLM.MaxTokens,
		Timeout: cfg.LLM.Timeout, Thinking: cfg.LLM.Thinking,
		ReasoningFields: cfg.LLM.ReasoningFields, DisableStream: !cfg.LLM.Stream,
	})
	recorder := s.newAuditRecorder(sess, scope)
	ag := agent.New(agent.Options{
		DisableAccessRequestDraft: !cfg.Platform.SelfServiceEnabled,
		DisabledTools:             cfg.Agent.DisabledTools,
		LLM:                       client, Tools: tools.NewRegistry(), Session: sess, Ask: req.Ask,
		Flow: agentFlow(writer), Recorder: recorder, Tracer: tracer,
		ConfigSnapshot: chatConfigSnapshot(cfg, selected),
		MaxIterations:  cfg.Agent.MaxIterations, MaxToolCalls: cfg.Agent.MaxToolCalls,
		Timeout: cfg.Agent.Timeout, ClosingWindow: cfg.Agent.ClosingWindow,
		ToolCalling: cfg.Agent.ToolCalling, ResultMaxBytes: cfg.Agent.ResultMaxBytes,
		TurnMaxBytes: cfg.Agent.TurnMaxBytes, HistoryTurns: cfg.Agent.HistoryTurns,
		ContextWindow:  cfg.Agent.ContextWindow,
		OutputTokens:   agent.OutputBudget(cfg.Agent.ContextWindow, cfg.LLM.MaxTokens),
		ModelMaxOutput: cfg.LLM.MaxTokens, ModelID: selected,
		TurnUserID: req.UserID, TurnID: req.TurnID, UserMessageRecorded: req.PreRegisteredTurn,
		Capabilities: s.capabilityFacts(cfg, "general"),
		UsageGuard:   s.usageGuard(cfg),
	})
	go s.runChat(runCtx, ag, sess, req, events, recorder, writer, cancel, scope)
	return events, nil
}
