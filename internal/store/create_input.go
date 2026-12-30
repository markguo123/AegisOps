package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/sse"
	"time"
)

type CreateInputStore interface {
	EnsureCreateInputs(context.Context, string, []model.CreateSecretInput) error
	ReadCreateInputs(context.Context, string) (map[string]model.CreateSecretInput, error)
	SubmitCreateInput(context.Context, string, string, string, uint64, string) error
	ReadCreateInput(context.Context, string, string, string) (*model.CreateSecretInput, error)
}

func CreateInputID(execution, identity string) string {
	return "secret-input-" + ExecutionFieldDigest(execution+"\x00"+identity)
}
func (s *dbStore) EnsureCreateInputs(ctx context.Context, execution string, inputs []model.CreateSecretInput) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		var session, actor, turn string
		var expiry time.Time
		if e := tx.QueryRowContext(ctx, `SELECT e.session_id,e.actor_id,r.turn_id,a.expires_at FROM executions e JOIN task_runs r ON r.run_id=e.run_id JOIN task_approvals a ON a.approval_id=e.approval_id WHERE e.execution_id=? AND e.tool_name='create_resource' AND e.approval_kind='human'`, execution).Scan(&session, &actor, &turn, &expiry); e != nil {
			return e
		}
		for _, input := range inputs {
			if input.ExecutionID != execution || input.SessionID != session || input.ActorID != actor || input.Ciphertext != "" {
				return ErrApprovalConflict
			}
			input.ExpiresAt = expiry
			id := CreateInputID(execution, input.Identity())
			var count int
			if e := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM gateway_requests WHERE observation_id=?", id).Scan(&count); e != nil {
				return e
			}
			if count > 0 {
				continue
			}
			raw, _ := json.Marshal(input)
			if _, e := tx.ExecContext(ctx, "INSERT INTO gateway_requests(observation_id,execution_id,gateway_id,data,created_at)VALUES(?,?,?,?,?)", id, execution, "api-create-input", string(raw), executionNow()); e != nil {
				return e
			}
			card := &sse.Interaction{InteractionID: id, TurnID: turn, Kind: sse.InteractionSecretRead, Status: sse.InteractionPending, Title: "输入创建 Secret 的值", Prompt: "为 " + input.Namespace + "/" + input.Name + " 的 " + input.Key + " 提供值。仅用于本次创建，不进入模型或聊天记录。", Tool: "create_resource", Secret: true, ExpiresAt: &expiry}
			if e := s.projectRunApproval(ctx, tx, session, card); e != nil {
				return e
			}
		}
		return nil
	})
}
func (s *dbStore) ReadCreateInput(ctx context.Context, session, actor, id string) (*model.CreateSecretInput, error) {
	var raw string
	if e := s.db.QueryRowContext(ctx, "SELECT data FROM gateway_requests WHERE observation_id=? AND gateway_id='api-create-input'", id).Scan(&raw); e != nil {
		return nil, e
	}
	var input model.CreateSecretInput
	if json.Unmarshal([]byte(raw), &input) != nil || input.SessionID != session || input.ActorID != actor || !input.ExpiresAt.After(executionNow()) || CreateInputID(input.ExecutionID, input.Identity()) != id {
		return nil, ErrApprovalConflict
	}
	return &input, nil
}
func (s *dbStore) ReadCreateInputs(ctx context.Context, execution string) (map[string]model.CreateSecretInput, error) {
	rows, e := s.db.QueryContext(ctx, "SELECT data FROM gateway_requests WHERE execution_id=? AND gateway_id='api-create-input'", execution)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	result := map[string]model.CreateSecretInput{}
	for rows.Next() {
		var raw string
		if e = rows.Scan(&raw); e != nil {
			return nil, e
		}
		var input model.CreateSecretInput
		if json.Unmarshal([]byte(raw), &input) != nil || input.ExecutionID != execution || !input.ExpiresAt.After(executionNow()) {
			return nil, ErrApprovalConflict
		}
		if input.Ciphertext == "" {
			return nil, ErrSecretConsumerNotReady
		}
		result[input.Identity()] = input
	}
	return result, rows.Err()
}
func (s *dbStore) SubmitCreateInput(ctx context.Context, session, actor, id string, revision uint64, sealed string) error {
	if sealed == "" || len(sealed) > 48<<10 || revision == 0 {
		return ErrApprovalConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		owner, e := s.lockPersonalSource(ctx, tx, session)
		if e != nil || owner != actor {
			return ErrApprovalConflict
		}
		var raw string
		var used sql.NullString
		if e = tx.QueryRowContext(ctx, "SELECT data,used_by FROM gateway_requests WHERE observation_id=? AND gateway_id='api-create-input'", id).Scan(&raw, &used); e != nil {
			return e
		}
		var input model.CreateSecretInput
		if used.Valid || json.Unmarshal([]byte(raw), &input) != nil || input.SessionID != session || input.ActorID != actor || input.Ciphertext != "" || !input.ExpiresAt.After(executionNow()) {
			return ErrApprovalConflict
		}
		var payload []byte
		if e = tx.QueryRowContext(ctx, "SELECT payload FROM chat_items WHERE session_id=? AND item_id=?", session, id).Scan(&payload); e != nil {
			return e
		}
		var card sse.Interaction
		if json.Unmarshal(payload, &card) != nil || card.Revision != revision || card.Status != sse.InteractionPending || !card.Secret {
			return ErrApprovalConflict
		}
		var state string
		if e = tx.QueryRowContext(ctx, "SELECT status FROM executions WHERE execution_id=?", input.ExecutionID).Scan(&state); e != nil {
			return e
		}
		if state != "pending_approval" && state != "approved" && state != "claimed" && state != "running" {
			return ErrApprovalConflict
		}
		input.Ciphertext = sealed
		rawBytes, _ := json.Marshal(input)
		if e = executionAffected(ErrApprovalConflict, tx.ExecContext, ctx, "UPDATE gateway_requests SET data=?,used_by=? WHERE observation_id=? AND used_by IS NULL", string(rawBytes), actor, id); e != nil {
			return e
		}
		card.Status = sse.InteractionAnswered
		card.Answer = "已安全接收"
		return s.projectRunApproval(ctx, tx, session, &card)
	})
}
