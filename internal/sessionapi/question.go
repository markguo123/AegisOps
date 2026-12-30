package sessionapi

import (
	"net/http"

	"github.com/k8s-ai/k8s-ai/internal/decision"
)

// The legacy in-process question waiter cannot survive Runtime handoff. Keep
// the HTTP shape for old clients without accepting or replaying stale answers.
func (s *Server) handleQuestion(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.ownedSession(r, id)
	if err != nil {
		writeSessionAccessError(w, err)
		return
	}
	principal, _ := principalFrom(r)
	if principal.User == nil || sess.UserID != principal.User.ID {
		writeError(w, http.StatusForbidden, decision.ErrStale)
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	writeError(w, http.StatusConflict, decision.ErrStale)
}
