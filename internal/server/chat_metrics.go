package server

import (
	"context"
	"net/http"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/service"
)

// chatMetricsService 是生产指标看板的最小依赖（service.chatService 满足）。
type chatMetricsService interface {
	ChatMetrics(ctx context.Context, window time.Duration) (*service.ChatMetrics, error)
}

// WithChatMetrics 装配生产指标聚合面（V4 P3 D8）。链式可选，未装配时返回 501。
func (s *Server) WithChatMetrics(svc chatMetricsService) *Server {
	if isNilService(svc) {
		s.chatMetrics = nil
		return s
	}
	s.chatMetrics = svc
	return s
}

// handleChatMetrics GET /api/v1/chat/metrics?window=24h：管理员生产指标看板。
func (s *Server) handleChatMetrics(w http.ResponseWriter, r *http.Request) {
	if s.chatMetrics == nil {
		writeError(w, r, http.StatusNotImplemented, codeInternal, "chat metrics is not configured")
		return
	}
	window := 24 * time.Hour
	if q := r.URL.Query().Get("window"); q != "" {
		d, err := time.ParseDuration(q)
		if err != nil || d <= 0 {
			writeError(w, r, http.StatusBadRequest, codeInvalidArgument, "window must be a positive duration like 24h")
			return
		}
		window = d
	}
	metrics, err := s.chatMetrics.ChatMetrics(r.Context(), window)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, codeInternal, "chat metrics aggregation failed")
		return
	}
	writeOK(w, r, http.StatusOK, metrics)
}