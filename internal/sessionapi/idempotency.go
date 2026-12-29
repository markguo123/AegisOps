package sessionapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

var errIdempotencyUnavailable = errors.New("session idempotency store unavailable")

type sessionIdempotentCreator interface {
	CreateSessionIdempotent(context.Context, service.SessionCreateRequest) (*session.Session, bool, error)
}

type sessionIdempotentLookup interface {
	LookupCreateSessionIdempotency(context.Context, service.SessionCreateRequest) (*session.Session, error)
}

type turnIdempotencyLookup interface {
	LookupTurnIdempotency(context.Context, service.TurnReservationRequest) (*service.TurnReservation, error)
}

type turnReserver interface {
	ReserveTurn(context.Context, service.TurnReservationRequest) (*service.TurnReservation, error)
}

type runInterrupter interface {
	InterruptRun(context.Context, string) error
}

func idempotencyScopeKey(userID, operation, key string) string {
	return userID + "\x00" + operation + "\x00" + key
}

func fallbackIdempotencyFingerprint(parts ...string) string {
	h := sha256.New()
	for i, part := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func createRequestFingerprint(mode session.Mode, cluster, namespace string) string {
	raw, _ := json.Marshal(struct {
		Mode      session.Mode `json:"mode"`
		ClusterID string       `json:"clusterId"`
		Namespace string       `json:"namespace"`
	}{Mode: mode, ClusterID: cluster, Namespace: namespace})
	return string(raw)
}

func sendRequestFingerprint(req service.TurnReservationRequest) string {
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

func (s *Server) fallbackSendDuplicateLocked(req service.TurnReservationRequest) (*idempotencyEntry, error) {
	scope := idempotencyScopeKey(req.UserID, store.IdempotencyOperationSendMessage, req.IdempotencyKey)
	entry, ok := s.idempotency[scope]
	if !ok {
		return nil, nil
	}
	if entry.invalidated || !time.Now().Before(entry.expires) {
		if !entry.invalidated {
			entry.invalidated = true
			s.idempotency[scope] = entry
		}
		return nil, store.ErrIdempotencyExpired
	}
	fp := fallbackIdempotencyFingerprint(req.UserID, store.IdempotencyOperationSendMessage, sendRequestFingerprint(req))
	if entry.fingerprint != fp || entry.sessionID != req.SessionID {
		return nil, store.ErrIdempotencyConflict
	}
	return &entry, nil
}

func (s *Server) checkSendVisibility(r *http.Request, id, userID string) error {
	fresh, err := s.readableSession(r, id)
	if err != nil {
		return err
	}
	if fresh.UserID != userID {
		return session.ErrNotFound
	}
	return nil
}

func writeSendIdempotencyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrIdempotencyExpired):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrExists):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, store.ErrActiveRunConflict):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, service.ErrInvalidChatSkills):
		writeError(w, http.StatusBadRequest, err)
	case errors.Is(err, errIdempotencyUnavailable):
		writeError(w, http.StatusServiceUnavailable, err)
	default:
		writeSessionAccessError(w, err)
	}
}

func writeSendDuplicate(w http.ResponseWriter, res *service.TurnReservation) {
	writeJSON(w, http.StatusAccepted, map[string]any{
		"sessionId": res.SessionID, "turnId": res.TurnID,
		"status": res.Status, "protocolVersion": sse.ProtocolVersion, "duplicate": true,
	})
}

func writeSendFallbackDuplicate(w http.ResponseWriter, sessionID string, entry *idempotencyEntry) {
	writeJSON(w, http.StatusAccepted, map[string]any{
		"sessionId": sessionID, "turnId": entry.turnID,
		"status": entry.status, "protocolVersion": sse.ProtocolVersion, "duplicate": true,
	})
}
