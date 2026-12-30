package sessionapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/session"
	"github.com/k8s-ai/k8s-ai/internal/settings"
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
	case errors.Is(err, settings.ErrModelNotConfigured), errors.Is(err, service.ErrChatModelUnavailable):
		writeError(w, http.StatusConflict, err)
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
