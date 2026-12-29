package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/skills"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestReserveExplicitSkillRuntimeTurn(t *testing.T) {
	testReserveExplicitSkillRuntimeTurn(t, persistTestStore(t))
}

func TestReserveExplicitSkillRuntimeTurnMySQL(t *testing.T) {
	testReserveExplicitSkillRuntimeTurn(t, openFlowMySQL(t))
}

func testReserveExplicitSkillRuntimeTurn(t *testing.T, st store.Store) {
	t.Helper()
	ctx := t.Context()
	svc, _ := newGeneralTestServiceWithStore(t, &recordingLLM{}, st)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	created, _, err := svc.CreateSessionIdempotent(ctx, SessionCreateRequest{
		UserID: "u", Mode: session.ModeCluster, Cluster: "c", Model: "qwen-plus", IdempotencyKey: "draft",
		Coverage: []byte(`{"version":1,"clusterId":"c","targets":[{"clusterId":"c","actions":["read"]}]}`),
	})
	must(err)
	skill := &store.Skill{Name: "runtime-skill", Source: string(skills.SourceCustom), Enabled: true,
		Spec: skills.Skill{Type: skills.TypeProcedural, Source: skills.SourceCustom, Name: "runtime-skill",
			Domain: "network", Version: "1.0.0", Description: "Runtime methodology", Body: "private-body-marker"}}
	must(st.Skills().Upsert(ctx, skill))
	req := TurnReservationRequest{SessionID: created.ID, TurnID: "turn-skill", UserID: "u",
		Query: "diagnose", IdempotencyKey: "send-skill", QueueRuntime: true}
	for _, name := range []string{" ", "unknown-skill"} {
		req.Skills = []string{"runtime-skill", name}
		if strings.TrimSpace(name) == "" {
			req.Skills = []string{name}
		}
		if _, err := svc.ReserveTurn(ctx, req); !errors.Is(err, ErrInvalidChatSkills) {
			t.Fatalf("invalid selection accepted: %v", err)
		}
	}
	req.Skills = []string{" RUNTIME-SKILL ", "runtime-skill"}
	first, err := svc.ReserveTurn(ctx, req)
	must(err)
	snapshot, err := st.(store.RuntimeAPIStore).GetRunSnapshot(ctx, "run-"+first.TurnID)
	must(err)
	if snapshot.Skills != `["runtime-skill"]` || strings.Contains(snapshot.Input, "private-body-marker") {
		t.Fatalf("unexpected persisted selection: %q %q", snapshot.Skills, snapshot.Input)
	}
	repeat, err := svc.ReserveTurn(ctx, req)
	must(err)
	if !repeat.Duplicate || repeat.TurnID != first.TurnID {
		t.Fatalf("unexpected duplicate: %+v", repeat)
	}
	must(st.(interface {
		CancelRuntimeChatRun(context.Context, string, string) error
	}).CancelRuntimeChatRun(ctx, created.ID, "u"))
	snapshot, err = st.(store.RuntimeAPIStore).GetRunSnapshot(ctx, "run-"+first.TurnID)
	must(err)
	if snapshot.Status != "canceled" {
		t.Fatalf("status after cancel = %s", snapshot.Status)
	}
}
