package model

import (
	"errors"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

type KubernetesEventFilter struct {
	Kind, Name, UID, EventType string
	Since                      time.Time
}

type KubernetesEventQuery struct {
	Kind         string `json:"kind,omitempty"`
	Name         string `json:"name,omitempty"`
	UID          string `json:"uid,omitempty"`
	Type         string `json:"type,omitempty"`
	SinceSeconds *int64 `json:"sinceSeconds,omitempty"`
	Limit        *int   `json:"limit,omitempty"`
}

func (q KubernetesEventQuery) Filter(now time.Time) (KubernetesEventFilter, int, error) {
	filter := KubernetesEventFilter{Kind: q.Kind, Name: q.Name, UID: q.UID, EventType: q.Type}
	limit := 20
	if q.Limit != nil {
		limit = *q.Limit
	}
	if limit < 1 || limit > 200 || len(q.UID) > 253 ||
		len(q.Kind) > 253 || len(q.Name) > 253 || len(q.Type) > 253 {
		return filter, 0, errors.New("invalid event query")
	}
	if q.SinceSeconds != nil {
		n := *q.SinceSeconds
		if n <= 0 || n > (1<<63-1)/int64(time.Second) {
			return filter, 0, errors.New("invalid event time window")
		}
		filter.Since = now.Add(-time.Duration(n) * time.Second)
	}
	return filter, limit, nil
}

func EventLastObserved(e corev1.Event) time.Time {
	if e.Series != nil && !e.Series.LastObservedTime.IsZero() {
		return e.Series.LastObservedTime.Time
	}
	if !e.LastTimestamp.IsZero() {
		return e.LastTimestamp.Time
	}
	if !e.EventTime.IsZero() {
		return e.EventTime.Time
	}
	if !e.FirstTimestamp.IsZero() {
		return e.FirstTimestamp.Time
	}
	return e.CreationTimestamp.Time
}

func RecentKubernetesEvents(events []corev1.Event, filter KubernetesEventFilter, limit int) ([]map[string]any, bool) {
	matching := make([]corev1.Event, 0)
	for _, e := range events {
		obj := e.InvolvedObject
		if filter.Kind != "" && !strings.EqualFold(obj.Kind, filter.Kind) ||
			filter.Name != "" && obj.Name != filter.Name ||
			filter.UID != "" && string(obj.UID) != filter.UID ||
			filter.EventType != "" && !strings.EqualFold(e.Type, filter.EventType) ||
			EventLastObserved(e).Before(filter.Since) {
			continue
		}
		matching = append(matching, e)
	}
	sort.SliceStable(matching, func(i, j int) bool {
		a, b := matching[i], matching[j]
		if at, bt := EventLastObserved(a), EventLastObserved(b); !at.Equal(bt) {
			return at.After(bt)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.UID < b.UID
	})
	limited := len(matching) > limit
	if limited {
		matching = matching[:limit]
	}
	items := make([]map[string]any, 0, len(matching))
	for _, e := range matching {
		items = append(items, SummarizeKubernetesEvent(e))
	}
	return items, limited
}

func SummarizeKubernetesEvent(e corev1.Event) map[string]any {
	return map[string]any{
		"namespace":     e.Namespace,
		"kind":          e.InvolvedObject.Kind,
		"name":          e.InvolvedObject.Name,
		"type":          e.Type,
		"reason":        e.Reason,
		"message":       e.Message,
		"count":         e.Count,
		"lastTimestamp": EventLastObserved(e),
		"objectUID":     e.InvolvedObject.UID,
		"eventName":     e.Name,
		"source":        e.Source.Component,
	}
}
