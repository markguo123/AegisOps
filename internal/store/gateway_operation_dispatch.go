package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type GatewayOperationDispatchStore interface {
	AdmitGatewayOperationRequest(context.Context, ExecutionFence, string, string, string, int, string, string) error
	CompleteGatewayOperationRequest(context.Context, ExecutionFence, string, string, int, string, bool) error
}

func operationDispatchID(fence ExecutionFence, permit string, ordinal int) string {
	return GatewayObservationID(fence.ExecutionID, fence.Generation, fmt.Sprintf("operation-dispatch/%s/%d", permit, ordinal))
}

func (s *dbStore) AdmitGatewayOperationRequest(ctx context.Context, fence ExecutionFence, leaseID, permitID, dispatchID string, ordinal int, digest, gateway string) error {
	if ordinal < 0 || ordinal >= 64 || digest == "" || gateway == "" {
		return ErrGatewayDispatchConflict
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		status, spec, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		now := executionNow()
		if status != "claimed" && status != "running" || !until.Valid || !until.Time.After(now) {
			return ErrExecutionClaimConflict
		}
		permit, err := readExecutionPermit(ctx, tx.QueryRowContext, permitID, dispatchID)
		if err != nil || permit.ExecutionID != fence.ExecutionID || permit.ClaimGeneration != fence.Generation || permit.SpecDigest != spec || permit.TargetLeaseRef != leaseID || !permit.ConsumedAt.Valid || !permit.ExpiresAt.After(now) {
			return ErrGatewayDispatchConflict
		}
		var owner string
		var expires sql.NullTime
		var revoked sql.NullTime
		if err := tx.QueryRowContext(ctx, "SELECT execution_id,expires_at,revoked_at FROM target_access_leases WHERE lease_id=?", leaseID).Scan(&owner, &expires, &revoked); err != nil {
			return err
		}
		if owner != fence.ExecutionID || revoked.Valid || !expires.Valid || !expires.Time.After(now) {
			return ErrTargetLeaseConflict
		}
		if ordinal > 0 {
			var completed sql.NullString
			if err := tx.QueryRowContext(ctx, "SELECT used_by FROM gateway_requests WHERE observation_id=?", operationDispatchID(fence, permitID, ordinal-1)).Scan(&completed); err != nil || !completed.Valid || completed.String != "succeeded" {
				return ErrGatewayDispatchConflict
			}
		}
		raw, _ := json.Marshal(map[string]any{"kind": "operation_dispatch", "permitId": permitID, "dispatchId": dispatchID, "ordinal": ordinal, "digest": digest})
		_, err = tx.ExecContext(ctx, "INSERT INTO gateway_requests(observation_id,execution_id,gateway_id,data,created_at) VALUES(?,?,?,?,?)", operationDispatchID(fence, permitID, ordinal), fence.ExecutionID, gateway, string(raw), now)
		if err != nil {
			return ErrGatewayDispatchConflict
		}
		return nil
	})
}

func (s *dbStore) CompleteGatewayOperationRequest(ctx context.Context, fence ExecutionFence, permitID, gateway string, ordinal int, digest string, success bool) error {
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		if _, _, _, err := s.lockCanonicalExecution(ctx, tx, fence); err != nil {
			return err
		}
		var raw, owner string
		if err := tx.QueryRowContext(ctx, "SELECT data,gateway_id FROM gateway_requests WHERE observation_id=?", operationDispatchID(fence, permitID, ordinal)).Scan(&raw, &owner); err != nil {
			return err
		}
		var record struct {
			Digest string `json:"digest"`
		}
		if owner != gateway || json.Unmarshal([]byte(raw), &record) != nil || record.Digest != digest {
			return ErrGatewayDispatchConflict
		}
		status := "failed"
		if success {
			status = "succeeded"
		}
		return executionAffected(ErrGatewayDispatchConflict, tx.ExecContext, ctx, "UPDATE gateway_requests SET used_by=? WHERE observation_id=? AND used_by IS NULL", status, operationDispatchID(fence, permitID, ordinal))
	})
}
