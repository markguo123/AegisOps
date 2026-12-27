package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/security"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

var errIdempotencyUnavailable = errors.New("session idempotency store unavailable")

// SessionCreateRequest is the durable create contract used by the new Web
// draft flow. Coverage is already authorized by the HTTP layer.
type SessionCreateRequest struct {
	ID             string
	UserID         string
	Mode           session.Mode
	Cluster        string
	Namespace      string
	Model          string
	Coverage       []byte
	IdempotencyKey string
}

// TurnReservationRequest identifies one send-message request for durable
// idempotency and first-turn registration.
type TurnReservationRequest struct {
	QueueRuntime   bool
	SessionID      string
	TurnID         string
	UserID         string
	Query          string
	ModelID        string
	Skills         []string
	IdempotencyKey string
}

// TurnReservation is either a new pending turn or the original accepted turn.
type TurnReservation struct {
	SessionID string
	TurnID    string
	Status    session.TurnStatus
	Duplicate bool
}

func canonicalCreateMaterial(mode session.Mode, cluster, namespace string) string {
	raw, _ := json.Marshal(struct {
		Mode      session.Mode `json:"mode"`
		ClusterID string       `json:"clusterId"`
		Namespace string       `json:"namespace"`
	}{Mode: mode, ClusterID: cluster, Namespace: namespace})
	return string(raw)
}

func canonicalSendMaterial(req TurnReservationRequest) string {
	skills := req.Skills
	if skills == nil {
		skills = []string{}
	}
	raw, _ := json.Marshal(struct {
		SessionID string   `json:"sessionId"`
		Query     string   `json:"query"`
		ModelID   string   `json:"modelId"`
		Skills    []string `json:"skills"`
	}{SessionID: req.SessionID, Query: req.Query, ModelID: req.ModelID, Skills: skills})
	return string(raw)
}

// LookupCreateSessionIdempotency checks a draft key before target authorization
// so same-key/different-target retries consistently return 409 without
// distinguishing target authorization failure from key conflict.
func (s *chatService) LookupCreateSessionIdempotency(ctx context.Context, req SessionCreateRequest) (*session.Session, error) {
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, nil
	}
	idemStore, ok := s.store.(store.ChatIdempotencyStore)
	if !ok {
		return nil, errIdempotencyUnavailable
	}
	result, err := idemStore.LookupChatIdempotency(ctx, req.UserID, store.IdempotencyOperationCreateSession, req.IdempotencyKey,
		canonicalCreateMaterial(req.Mode, req.Cluster, req.Namespace))
	if err != nil {
		return nil, err
	}
	if !result.Duplicate {
		return nil, nil
	}
	dup, err := s.sessions.Get(result.SessionID)
	if err != nil {
		return nil, err
	}
	mode, err := dup.PlatformMode()
	if err != nil || dup.UserID != req.UserID || mode != req.Mode {
		return nil, session.ErrForbidden
	}
	if req.Mode == session.ModeCluster && dup.Cluster != req.Cluster {
		return nil, session.ErrForbidden
	}
	return dup, nil
}

// CreateSessionIdempotent atomically maps the draft key to a new pending
// session, or returns the existing session for a same-key/same-target retry.
func (s *chatService) CreateSessionIdempotent(ctx context.Context, req SessionCreateRequest) (*session.Session, bool, error) {
	if req.UserID == "" {
		return nil, false, session.ErrForbidden
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, false, fmt.Errorf("idempotency key required")
	}
	cs, ok := s.store.(store.ChatStore)
	if !ok {
		return nil, false, errIdempotencyUnavailable
	}
	if _, ok := s.store.(store.ChatIdempotencyStore); !ok {
		return nil, false, errIdempotencyUnavailable
	}
	id := req.ID
	if id == "" {
		id = session.NewID()
	}
	now := time.Now().UTC()
	sess := &session.Session{
		ID: id, UserID: req.UserID, Model: req.Model, State: "idle",
		PendingFirstTurn: true, CreatedAt: now, LastModified: now,
	}
	switch req.Mode {
	case session.ModeGeneral:
		if req.Cluster != "" || req.Namespace != "" || len(req.Coverage) != 0 {
			return nil, false, fmt.Errorf("general session must not carry a target")
		}
		sess.Mode = session.ModeGeneral
	case session.ModeCluster:
		if req.Cluster == "" {
			return nil, false, fmt.Errorf("cluster session requires clusterId")
		}
		sess.Mode = session.ModeCluster
		sess.Name = "Session " + id
		sess.Cluster = req.Cluster
		sess.Coverage = append([]byte(nil), req.Coverage...)
	default:
		return nil, false, fmt.Errorf("invalid session mode")
	}
	if mode, err := sess.PlatformMode(); err != nil || mode != req.Mode {
		return nil, false, fmt.Errorf("invalid session mode or target")
	}
	result, err := cs.CommitChat(ctx, store.ChatCommit{
		CreateSession: true,
		CommandID:     "create-session:" + id,
		SessionID:     id,
		ExpectedHead:  0,
		Session:       sess,
		Idempotency: &store.ChatIdempotency{
			UserID:    req.UserID,
			Operation: store.IdempotencyOperationCreateSession,
			Key:       req.IdempotencyKey,
			Material:  canonicalCreateMaterial(req.Mode, req.Cluster, req.Namespace),
		},
	})
	if err != nil {
		return nil, false, err
	}
	if result.Idempotency.Duplicate {
		dup, err := s.sessions.Get(result.Idempotency.SessionID)
		if err != nil {
			return nil, false, err
		}
		mode, modeErr := dup.PlatformMode()
		if modeErr != nil || dup.UserID != req.UserID || mode != req.Mode {
			return nil, false, session.ErrForbidden
		}
		if req.Mode == session.ModeCluster && dup.Cluster != req.Cluster {
			return nil, false, session.ErrForbidden
		}
		return dup, true, nil
	}
	return sess, false, nil
}

// LookupTurnIdempotency returns an existing accepted turn without binding a
// cluster or resolving model config, preserving recovery after config changes.
func (s *chatService) LookupTurnIdempotency(ctx context.Context, req TurnReservationRequest) (*TurnReservation, error) {
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return nil, nil
	}
	idemStore, ok := s.store.(store.ChatIdempotencyStore)
	if !ok {
		return nil, errIdempotencyUnavailable
	}
	result, err := idemStore.LookupChatIdempotency(ctx, req.UserID, store.IdempotencyOperationSendMessage, req.IdempotencyKey, canonicalSendMaterial(req))
	if err != nil {
		return nil, err
	}
	if !result.Duplicate {
		return nil, nil
	}
	return &TurnReservation{
		SessionID: result.SessionID,
		TurnID:    result.TurnID,
		Status:    result.TurnStatus,
		Duplicate: true,
	}, nil
}

// ReserveTurn atomically registers a pending turn, the user message, session
// visibility and the idempotency mapping before any model or tool execution.
func (s *chatService) ReserveTurn(ctx context.Context, req TurnReservationRequest) (*TurnReservation, error) {
	if s.store == nil {
		return nil, errIdempotencyUnavailable
	}
	cs, ok := s.store.(store.ChatStore)
	if !ok {
		return nil, errIdempotencyUnavailable
	}
	if _, ok := s.store.(store.ChatIdempotencyStore); !ok {
		return nil, errIdempotencyUnavailable
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" || strings.TrimSpace(req.TurnID) == "" || strings.TrimSpace(req.SessionID) == "" {
		return nil, fmt.Errorf("invalid turn reservation")
	}
	material := canonicalSendMaterial(req)
	if hit, err := s.LookupTurnIdempotency(ctx, req); err != nil || hit != nil {
		return hit, err
	}
	if s.startupErr != nil {
		return nil, fmt.Errorf("recover interrupted chat runs: %w", s.startupErr)
	}
	cfg, err := s.effectiveConfig(ctx)
	if err != nil {
		return nil, err
	}
	cfg, selected, err := ResolveConfiguredModel(cfg, req.ModelID)
	if err != nil {
		return nil, err
	}
	redactor := security.NewRedactor()
	for attempt := 0; attempt < 3; attempt++ {
		sess, err := s.sessions.Get(req.SessionID)
		if err != nil {
			return nil, err
		}
		if req.UserID == "" || sess.UserID != req.UserID {
			return nil, session.ErrForbidden
		}
		if _, err := sess.PlatformMode(); err != nil {
			return nil, session.ErrForbidden
		}
		var run *store.RunSpec
		if req.QueueRuntime {
			if (sess.Mode != session.ModeGeneral && sess.Mode != session.ModeCluster) || len(req.Skills) != 0 {
				return nil, session.ErrForbidden
			}
			history := make([]session.Message, 0)
			remaining := 256 << 10
			for i := len(sess.Messages) - 1; i >= 0 && len(history) < 2*max(1, cfg.Agent.HistoryTurns); i-- {
				message := sess.Messages[i]
				if (message.Role != "user" && message.Role != "assistant") || message.Type != "text" {
					continue
				}
				content := redactor.Redact(message.Content)
				if len(content) > remaining {
					break
				}
				remaining -= len(content)
				history = append(history, session.Message{Role: message.Role, Type: "text", Content: content})
			}
			slices.Reverse(history)
			input, err := json.Marshal(struct {
				Mode          string            `json:"mode"`
				Query         string            `json:"query"`
				History       []session.Message `json:"history,omitempty"`
				DisabledTools []string          `json:"disabledTools,omitempty"`
			}{string(sess.Mode), redactor.Redact(req.Query), history, cfg.Agent.DisabledTools})
			if err != nil {
				return nil, err
			}
			run = &store.RunSpec{RunID: "run-" + req.TurnID, SessionID: req.SessionID, TurnID: req.TurnID, Status: "pending",
				Input: string(input), ModelID: selected, Skills: "[]"}
		}
		now := time.Now().UTC()
		updated := *sess
		updated.Messages = append([]session.Message(nil), sess.Messages...)
		updated.PendingFirstTurn = false
		updated.AddMessage(session.Message{Role: "user", Type: "text", Content: req.Query, Timestamp: now})
		turn := &session.Turn{
			ID: req.TurnID, SessionID: req.SessionID, UserID: req.UserID,
			Status: session.TurnPending, Input: req.Query,
			ConfigSnapshot: chatConfigSnapshot(cfg, selected),
			StartedAt:      time.Time{}, CreatedAt: now, UpdatedAt: now,
		}
		event := sse.NewEvent(req.SessionID, req.TurnID, sse.EventTurnStatus, sse.TurnStatusData{
			TurnID: req.TurnID, SessionID: req.SessionID, Status: sse.TurnPending,
			Input: redactor.Redact(req.Query),
		})
		head, _, err := cs.ChatHead(ctx, req.SessionID)
		if err != nil {
			return nil, err
		}
		result, err := cs.CommitChat(ctx, store.ChatCommit{
			SessionID: req.SessionID, CommandID: "reserve:" + req.TurnID,
			ExpectedHead: head, Turn: turn, Session: &updated, RuntimeRun: run,
			Events: []sse.Event{event},
			Idempotency: &store.ChatIdempotency{
				UserID: req.UserID, Operation: store.IdempotencyOperationSendMessage,
				Key: req.IdempotencyKey, Material: material,
			},
		})
		if errors.Is(err, store.ErrChatHeadConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if result.Idempotency.Duplicate {
			return &TurnReservation{
				SessionID: result.Idempotency.SessionID,
				TurnID:    result.Idempotency.TurnID,
				Status:    result.Idempotency.TurnStatus,
				Duplicate: true,
			}, nil
		}
		return &TurnReservation{
			SessionID: req.SessionID, TurnID: req.TurnID,
			Status: session.TurnPending, Duplicate: false,
		}, nil
	}
	return nil, fmt.Errorf("turn reservation conflicted repeatedly")
}

// InterruptRun marks active turns failed after a synchronous start failure.
func (s *chatService) InterruptRun(ctx context.Context, sessionID string) error {
	recovery, ok := s.store.(interface {
		InterruptChatRun(context.Context, string) error
	})
	if !ok {
		return nil
	}
	return recovery.InterruptChatRun(ctx, sessionID)
}
