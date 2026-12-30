package store

import (
	"context"
	"encoding/json"
	"time"
)

type AggregateReadHistory struct {
	ExecutionID string
	Target      string
	Summary     json.RawMessage
	CreatedAt   time.Time
}

type AggregateReadHistoryStore interface {
	ListAggregateReadHistory(context.Context, string, string) ([]AggregateReadHistory, error)
}

// ListAggregateReadHistory reads existing receipts for one owner and session.
func (s *dbStore) ListAggregateReadHistory(ctx context.Context, actor, session string) ([]AggregateReadHistory, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.execution_id,e.target,r.summary,r.created_at FROM executions e JOIN execution_results r ON r.execution_id=e.execution_id WHERE e.actor_id=? AND e.session_id=? AND e.tool_name='scan_cluster' AND e.tool_version='1' AND e.status='succeeded' AND r.status='succeeded' ORDER BY r.created_at DESC,e.execution_id DESC LIMIT 20`, actor, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AggregateReadHistory
	for rows.Next() {
		var item AggregateReadHistory
		var summary string
		if err := rows.Scan(&item.ExecutionID, &item.Target, &summary, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.Summary = json.RawMessage(summary)
		out = append(out, item)
	}
	return out, rows.Err()
}
