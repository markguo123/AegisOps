package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/model"
)

type GatewayObservationStore interface {
	RecordGatewayObservation(context.Context, ExecutionFence, string, model.PodExecObservation) error
	GetGatewayObservation(context.Context, string) (*model.PodExecObservation, error)
}

func GatewayObservationID(executionID string, generation int64, requestID string) string {
	return model.PodExecObservationID(executionID, generation, requestID)
}

func (s *dbStore) RecordGatewayObservation(ctx context.Context, fence ExecutionFence, gateway string, input model.PodExecObservation) error {
	if gateway == "" || (input.Kind != "pod_exec_observation" && input.Kind != "resource_read_observation" && input.Kind != "secret_delivery_observation") || input.ExecutionID != fence.ExecutionID || input.Generation != fence.Generation || input.RequestID == "" || input.ObservationID != GatewayObservationID(input.ExecutionID, input.Generation, input.RequestID) {
		return ErrExecutionResultConflict
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return s.withChatTx(ctx, func(tx *sql.Tx) error {
		status, _, until, err := s.lockCanonicalExecution(ctx, tx, fence)
		if err != nil {
			return err
		}
		var saved, owner string
		err = tx.QueryRowContext(ctx, "SELECT data,gateway_id FROM gateway_requests WHERE observation_id=?", input.ObservationID).Scan(&saved, &owner)
		if err == nil {
			if saved != string(raw) || owner != gateway {
				return ErrExecutionResultConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := executionNow()
		if (status != "claimed" && status != "running") || !until.Valid || !until.Time.After(now) {
			return ErrExecutionClaimConflict
		}
		var leaseExecution string
		var expiry time.Time
		var revoked sql.NullTime
		if err := tx.QueryRowContext(ctx, "SELECT execution_id,expires_at,revoked_at FROM target_access_leases WHERE lease_id=?", input.LeaseID).Scan(&leaseExecution, &expiry, &revoked); err != nil {
			return err
		}
		if revoked.Valid || leaseExecution != input.ExecutionID || !expiry.After(now) || input.ExpiresAt.After(expiry) || !input.ExpiresAt.After(now) || input.ObservedAt.After(now.Add(time.Second)) || input.ObservedAt.Before(now.Add(-120*time.Second)) {
			return ErrExecutionResultConflict
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO gateway_requests(observation_id,execution_id,gateway_id,data,created_at) VALUES (?,?,?,?,?)", input.ObservationID, input.ExecutionID, gateway, string(raw), now)
		return mapErr(err, "record Gateway observation")
	})
}

func (s *dbStore) GetGatewayObservation(ctx context.Context, id string) (*model.PodExecObservation, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, "SELECT data FROM gateway_requests WHERE observation_id=?", id).Scan(&raw); err != nil {
		return nil, mapErr(err, "read Gateway observation")
	}
	var result model.PodExecObservation
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// bindGatewayObservationTx is part of the approval transaction, after run and
// actor checks. An observation is single-use even across concurrent proposals.
func (s *dbStore) bindGatewayObservationTx(ctx context.Context, tx *sql.Tx, spec ExecutionSpec) error {
	var target struct {
		ClusterID, Namespace, Name, Container, ContainerID, PodUID, ArgvDigest, ObservationID, IsolationSnapshot, ExecVerb string
	}
	if json.Unmarshal([]byte(spec.Target), &target) != nil || target.ObservationID == "" {
		return ErrExecutionResultConflict
	}
	query := "SELECT data,COALESCE(used_by,'') FROM gateway_requests WHERE observation_id=?"
	if s.dialect.name() == "mysql" {
		query += " FOR UPDATE"
	}
	var raw, used string
	if err := tx.QueryRowContext(ctx, query, target.ObservationID).Scan(&raw, &used); err != nil {
		return mapErr(err, "bind Gateway observation")
	}
	var fact model.PodExecObservation
	if json.Unmarshal([]byte(raw), &fact) != nil || fact.Failure != "" || !fact.RBACAllowed || !fact.ExpiresAt.After(executionNow()) || used != "" {
		return ErrExecutionResultConflict
	}
	var run, session, actor, version, status, tool, call, frozen string
	var generation int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(run_id,''),COALESCE(session_id,''),actor_id,credential_version,status,tool_name,tool_call_id,target,claim_generation FROM executions WHERE execution_id=?`, fact.ExecutionID).Scan(&run, &session, &actor, &version, &status, &tool, &call, &frozen, &generation); err != nil {
		return err
	}
	var observed model.PodExecObserveTarget
	if json.Unmarshal([]byte(frozen), &observed) != nil || run != spec.RunID || session != spec.SessionID || actor != spec.ActorID || version != spec.CredentialVersion || status != "succeeded" || tool != "pod_exec_observe" || generation != fact.Generation || call != spec.ToolCallID+".observe" || observed.ToolCallID != spec.ToolCallID || observed.ClusterID != target.ClusterID || observed.Namespace != target.Namespace || observed.Name != target.Name || observed.ArgvDigest != target.ArgvDigest || observed.Verb != target.ExecVerb || observed.Container != "" && observed.Container != target.Container || fact.Container != target.Container || fact.ContainerID != target.ContainerID || fact.PodUID != target.PodUID || fact.IsolationSnapshot != target.IsolationSnapshot || fact.CredentialVersion != spec.CredentialVersion || fact.Verb != target.ExecVerb {
		return ErrExecutionResultConflict
	}
	return executionAffected(ErrExecutionResultConflict, tx.ExecContext, ctx, "UPDATE gateway_requests SET used_by=? WHERE observation_id=? AND used_by IS NULL", spec.ExecutionID, target.ObservationID)
}
