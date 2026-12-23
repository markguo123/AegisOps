package controlapi

import "net/http"

func (h *Handler) notification(w http.ResponseWriter, r *http.Request) {
	if !token(h.instance) {
		fail(w, r, 503, "DEPENDENCY_UNAVAILABLE", "内部通知实例身份尚未就绪")
		return
	}
	var input struct {
		EventID       string `json:"eventId"`
		AggregateType string `json:"aggregateType"`
		AggregateID   string `json:"aggregateId"`
		Revision      int64  `json:"revision"`
		Type          string `json:"type"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !token(input.EventID) || !token(input.AggregateType) || !token(input.AggregateID) || !token(input.Type) || input.Revision < 0 {
		fail(w, r, 400, "INVALID_ARGUMENT", "通知引用无效")
		return
	}
	for _, kind := range []string{"cluster_tool", "sandbox", "host", "runtime"} {
		h.Notify(kind)
	}
	reply(w, r, 200, map[string]any{"instance": h.instance, "accepted": true}, nil)
}
