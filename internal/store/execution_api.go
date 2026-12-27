package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ExecutionCapability names a versioned tool supported by a claiming component.
type ExecutionCapability struct {
	ToolName    string `json:"toolName"`
	ToolVersion string `json:"toolVersion"`
}

type ExecutionRequestKey struct {
	Principal, Path, Key, Fingerprint string
	Method                            string
}

func requestMethod(key ExecutionRequestKey) string {
	if key.Method != "" {
		return key.Method
	}
	return "POST"
}

// ExecutionAPIReceipt is committed in the same transaction as the mutation.
// A nil receipt means an empty poll which has not yet reached its deadline.
type ControlAPIReceipt struct {
	Proposal        *RunExecutionProposal    `json:"proposal,omitempty"`
	Run             *RunClaim                `json:"run,omitempty"`
	Checkpoint      string                   `json:"checkpoint,omitempty"`
	Cursor          int64                    `json:"cursor,omitempty"`
	CertificatePEM  string                   `json:"certificatePem,omitempty"`
	Status          string                   `json:"status,omitempty"`
	Revision        int64                    `json:"revision,omitempty"`
	Claim           *CanonicalExecutionClaim `json:"claim,omitempty"`
	Permit          *ExecutionPermit         `json:"permit,omitempty"`
	LeaseUntil      time.Time                `json:"leaseUntil,omitempty"`
	CancelRequested bool                     `json:"cancelRequested,omitempty"`
	StatusCode      int                      `json:"statusCode"`
}
type ExecutionAPIReceipt = ControlAPIReceipt

type ExecutionClaimAPIStore interface {
	ClaimExecutionRequest(context.Context, ExecutionRequestKey, string, string, time.Duration, []ExecutionCapability, bool) (*ExecutionAPIReceipt, error)
	RenewExecutionRequest(context.Context, ExecutionRequestKey, ExecutionFence, string, time.Duration) (*ExecutionAPIReceipt, error)
}

var _ ExecutionClaimAPIStore = (*dbStore)(nil)

var errEmptyExecutionPoll = errors.New("store: execution poll still waiting")

type ExecutionPermitAPIStore interface {
	ConsumeExecutionPermitRequest(context.Context, ExecutionRequestKey, ExecutionFence, string, string) (*ExecutionAPIReceipt, error)
	StartExecutionRequest(context.Context, ExecutionRequestKey, ExecutionFence, string, string) (*ExecutionAPIReceipt, error)
	ReadExecutionRequest(context.Context, ExecutionRequestKey) (*ExecutionAPIReceipt, error)
	IssueExecutionPermitRequest(context.Context, ExecutionRequestKey, ExecutionFence, string, string, string) (*ExecutionAPIReceipt, error)
}

func (s *dbStore) ConsumeExecutionPermitRequest(ctx context.Context, key ExecutionRequestKey, fence ExecutionFence, permitID, dispatchID string) (*ExecutionAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ExecutionAPIReceipt, error) {
		if _, _, _, err := s.lockCanonicalExecution(ctx, tx, fence); err != nil {
			return nil, err
		}
		permit, err := readExecutionPermit(ctx, tx.QueryRowContext, permitID, "")
		if err != nil {
			return nil, err
		}
		query := "SELECT execution_id,expires_at,revoked_at FROM target_access_leases WHERE lease_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var executionID string
		var expiry time.Time
		var revoked sql.NullTime
		if err := tx.QueryRowContext(ctx, query, permit.TargetLeaseRef).Scan(&executionID, &expiry, &revoked); err != nil {
			return nil, mapErr(err, "check target lease before permit consumption")
		}
		if executionID != fence.ExecutionID || revoked.Valid || !expiry.After(executionNow()) {
			return nil, ErrTargetLeaseConflict
		}
		consumed, err := s.consumeExecutionPermitTx(ctx, tx, fence, permitID, dispatchID)
		if err != nil {
			return nil, err
		}
		return &ExecutionAPIReceipt{StatusCode: 200, Permit: consumed}, nil
	})
}
func (s *dbStore) StartExecutionRequest(ctx context.Context, key ExecutionRequestKey, fence ExecutionFence, permitID, dispatchID string) (*ExecutionAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ExecutionAPIReceipt, error) {
		if err := s.startCanonicalExecutionTx(ctx, tx, fence, permitID, dispatchID, "", ""); err != nil {
			return nil, err
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, "SELECT revision FROM executions WHERE execution_id=?", fence.ExecutionID).Scan(&revision); err != nil {
			return nil, err
		}
		return &ExecutionAPIReceipt{StatusCode: 200, Status: "running", Revision: revision}, nil
	})
}

func (s *dbStore) ReadExecutionRequest(ctx context.Context, key ExecutionRequestKey) (*ExecutionAPIReceipt, error) {
	record, err := s.GetIdempotent(ctx, key.Principal, requestMethod(key), key.Path, key.Key)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record.Fingerprint != key.Fingerprint {
		return nil, ErrIdempotencyConflict
	}
	if !record.Response.Valid {
		return nil, ErrExecutionClaimConflict
	}
	var receipt ExecutionAPIReceipt
	if err := json.Unmarshal([]byte(record.Response.String), &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}
func (s *dbStore) IssueExecutionPermitRequest(ctx context.Context, key ExecutionRequestKey, fence ExecutionFence, permitID, digest, leaseID string) (*ExecutionAPIReceipt, error) {
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ExecutionAPIReceipt, error) {
		if _, _, _, err := s.lockCanonicalExecution(ctx, tx, fence); err != nil {
			return nil, err
		}
		query := "SELECT execution_id,expires_at,revoked_at FROM target_access_leases WHERE lease_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		var owner string
		var expiry time.Time
		var revoked sql.NullTime
		if err := tx.QueryRowContext(ctx, query, leaseID).Scan(&owner, &expiry, &revoked); err != nil {
			return nil, mapErr(err, "get permit target lease")
		}
		if owner != fence.ExecutionID || revoked.Valid || !expiry.After(executionNow()) {
			return nil, ErrTargetLeaseConflict
		}
		permit, err := s.issueExecutionPermitTx(ctx, tx, fence, permitID, digest, leaseID)
		if err != nil {
			return nil, err
		}
		return &ExecutionAPIReceipt{StatusCode: 200, Permit: permit}, nil
	})
}

func (s *dbStore) ClaimExecutionRequest(ctx context.Context, key ExecutionRequestKey, executorType, workerID string, lease time.Duration, capabilities []ExecutionCapability, finishEmpty bool) (*ExecutionAPIReceipt, error) {
	if workerID == "" || !validExecutorType(executorType) || lease < 10*time.Second || lease > 120*time.Second || len(capabilities) == 0 || len(capabilities) > 64 {
		return nil, fmt.Errorf("invalid execution claim request")
	}
	for _, capability := range capabilities {
		if capability.ToolName == "" || capability.ToolVersion == "" {
			return nil, fmt.Errorf("invalid execution capability")
		}
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ExecutionAPIReceipt, error) {
		claim, err := s.claimExecutionTx(ctx, tx, executorType, workerID, lease, false, capabilities)
		if err == nil && claim == nil {
			claim, err = s.claimExecutionTx(ctx, tx, executorType, workerID, lease, true, capabilities)
		}
		if err != nil {
			return nil, err
		}
		if claim != nil {
			return &ExecutionAPIReceipt{Claim: claim, StatusCode: 200}, nil
		}
		if !finishEmpty {
			return nil, errEmptyExecutionPoll
		}
		return &ExecutionAPIReceipt{StatusCode: 204}, nil
	})
}

func validExecutorType(value string) bool {
	return value == "cluster_tool" || value == "sandbox" || value == "host"
}

func (s *dbStore) RenewExecutionRequest(ctx context.Context, key ExecutionRequestKey, fence ExecutionFence, executorType string, lease time.Duration) (*ExecutionAPIReceipt, error) {
	if fence.ExecutionID == "" || fence.WorkerID == "" || fence.Generation <= 0 || !validExecutorType(executorType) || lease < 10*time.Second || lease > 120*time.Second {
		return nil, fmt.Errorf("invalid execution renewal request")
	}
	return s.executionRequest(ctx, key, func(tx *sql.Tx) (*ExecutionAPIReceipt, error) {
		var actualType string
		query := "SELECT executor_type FROM executions WHERE execution_id=?"
		if s.dialect.name() == "mysql" {
			query += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, query, fence.ExecutionID).Scan(&actualType); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrExecutionClaimConflict
			}
			return nil, err
		}
		if actualType != executorType {
			return nil, ErrExecutionClaimConflict
		}
		until, cancelRequested, err := s.renewExecutionTx(ctx, tx, fence, lease)
		if err != nil {
			return nil, err
		}
		return &ExecutionAPIReceipt{StatusCode: 200, LeaseUntil: until, CancelRequested: cancelRequested}, nil
	})
}

func (s *dbStore) executionRequest(ctx context.Context, key ExecutionRequestKey, mutate func(*sql.Tx) (*ExecutionAPIReceipt, error)) (*ExecutionAPIReceipt, error) {
	method := requestMethod(key)
	if key.Principal == "" || key.Path == "" || key.Key == "" || key.Fingerprint == "" {
		return nil, fmt.Errorf("invalid execution request key")
	}
	var receipt *ExecutionAPIReceipt
	err := s.withChatTx(ctx, func(tx *sql.Tx) error {
		now := executionNow()
		// Insert first: concurrent requests with the same key serialize on its
		// unique index before either can claim a second execution. No pending
		// receipt survives an empty poll, failed mutation or process crash.
		_, err := tx.ExecContext(ctx, "INSERT INTO api_idempotency (principal,`method`,`path`,idem_key,fingerprint,created_at,expires_at) VALUES (?,?,?,?,?,?,?)",
			key.Principal, method, key.Path, key.Key, key.Fingerprint, now, now.AddDate(0, 0, 90))
		if err != nil {
			return err
		}
		receipt, err = mutate(tx)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE api_idempotency SET response=?,status_code=? WHERE "+idemKeyWhere,
			string(encoded), receipt.StatusCode, key.Principal, method, key.Path, key.Key)
		return err
	})
	if errors.Is(err, errEmptyExecutionPoll) {
		return nil, nil
	}
	if isUniqueViolation(err) {
		// The failed insert's transaction has been rolled back. Read from a
		// fresh snapshot, including the winner's atomic mutation and response.
		record, readErr := s.GetIdempotent(ctx, key.Principal, method, key.Path, key.Key)
		if readErr != nil {
			return nil, readErr
		}
		if record.Fingerprint != key.Fingerprint {
			return nil, ErrIdempotencyConflict
		}
		if !record.Response.Valid || !record.StatusCode.Valid {
			return nil, ErrExecutionClaimConflict
		}
		var original ExecutionAPIReceipt
		if err := json.Unmarshal([]byte(record.Response.String), &original); err != nil {
			return nil, fmt.Errorf("decode execution receipt: %w", err)
		}
		return &original, nil
	}
	if err != nil {
		var sqliteErr interface{ Code() int }
		if s.dialect.name() == "sqlite" && errors.As(err, &sqliteErr) && (sqliteErr.Code()&0xff == 5 || sqliteErr.Code()&0xff == 6) {
			return nil, ErrExecutionClaimConflict
		}
		return nil, err
	}
	return receipt, nil
}
