package service

import (
	"context"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/session"
)

// V4 P3 D8：生产指标从已落库 Turn 聚合，口径与方案一致。
func TestChatMetricsAggregation(t *testing.T) {
	svc, st := testChatServiceWithStore(t, &scriptedLLM{})
	ctx := context.Background()
	sess := &session.Session{ID: "metrics-s1", Name: "metrics", CreatedAt: time.Now()}
	if err := st.Sessions().Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	mk := func(id, input, output string, status session.TurnStatus, mutate func(*session.Turn)) {
		t.Helper()
		turn := &session.Turn{
			ID: id, SessionID: sess.ID, Status: status, Input: input, Output: output,
			CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}
		if mutate != nil {
			mutate(turn)
		}
		if err := st.Turns().Create(ctx, turn); err != nil {
			t.Fatal(err)
		}
	}
	// 终态 3 轮：1 轮零交付、1 轮 boundary 失败、1 轮正常；另 1 轮 running 不计入终态。
	mk("t1", "排查 mysql", "", session.TurnFailed, func(tn *session.Turn) {
		tn.ToolCalls = 4
		tn.FailureCounts = map[string]int{"SCOPE_DENIED": 1}
		tn.Approvals = 2
		tn.ApprovalWaitMs = 6000
		tn.TruncatedTools = 1
		tn.SynonymRetries = 1
	})
	mk("t2", "继续", "结论", session.TurnDone, func(tn *session.Turn) { tn.ToolCalls = 2 })
	mk("t3", "看下 pod", "结论", session.TurnDone, func(tn *session.Turn) { tn.ToolCalls = 4 })
	mk("t4", "进行中", "", session.TurnRunning, nil)

	provider, ok := svc.(ChatMetricsProvider)
	if !ok {
		t.Fatal("chatService should implement ChatMetricsProvider")
	}
	m, err := provider.ChatMetrics(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if m.Turns != 4 {
		t.Fatalf("turns = %d", m.Turns)
	}
	if m.ZeroDeliveryRate != 1.0/3 {
		t.Fatalf("zero delivery = %v", m.ZeroDeliveryRate)
	}
	if m.BoundaryShare != 1.0/3 {
		t.Fatalf("boundary share = %v", m.BoundaryShare)
	}
	if m.AvgToolCalls != 10.0/3 {
		t.Fatalf("avg tool calls = %v", m.AvgToolCalls)
	}
	if m.SynonymRetryRate != 0.1 || m.TruncationRate != 0.1 {
		t.Fatalf("retry/truncation = %v / %v", m.SynonymRetryRate, m.TruncationRate)
	}
	if m.ApprovalWaitAvgMs != 3000 {
		t.Fatalf("approval wait = %v", m.ApprovalWaitAvgMs)
	}
	if m.ContinueShare != 0.25 {
		t.Fatalf("continue share = %v", m.ContinueShare)
	}
}

func TestIsContinueInput(t *testing.T) {
	for _, q := range []string{"继续", " 继续 ", "Continue", "go on", "接着说"} {
		if !isContinueInput(q) {
			t.Errorf("%q should be continue", q)
		}
	}
	for _, q := range []string{"继续排查 mysql 为什么重启", "帮我看看", ""} {
		if isContinueInput(q) {
			t.Errorf("%q should not be continue", q)
		}
	}
}

func TestHasBoundaryFailure(t *testing.T) {
	if !hasBoundaryFailure(map[string]int{"SCOPE_DENIED": 1}) {
		t.Error("SCOPE_DENIED should be boundary")
	}
	if hasBoundaryFailure(map[string]int{"TIMEOUT": 1}) {
		t.Error("TIMEOUT is transient, not boundary")
	}
	if hasBoundaryFailure(nil) {
		t.Error("nil counts should be false")
	}
}