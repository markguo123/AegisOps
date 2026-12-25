package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

func migrateLegacyPodRequests(ctx context.Context, tx *sql.Tx, _ dialect) error {
	rows, err := tx.QueryContext(ctx, `SELECT data,applicant_id,cluster_id FROM access_requests
		WHERE status IN (?,?,?,?) AND data LIKE ?`, RequestPendingLocation, RequestPendingConfirmation, RequestPendingReview, RequestNeedsInfo, "%exec%")
	if err != nil {
		return err
	}
	var legacy []AccessRequest
	for rows.Next() {
		request, err := scanAccessRequest(rows)
		if err != nil {
			rows.Close()
			return err
		}
		if slices.Contains(request.Input.Capabilities, "exec") || slices.Contains(request.Actions, "exec") {
			legacy = append(legacy, request)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	for _, request := range legacy {
		expected := request.Version
		request.Status = RequestRejected
		request.Version++
		request.UpdatedAt = now
		const event = "reject"
		const note = "此申请包含已退役的容器内诊断权限。请按现有权限目录重新提交申请。"
		if err := requestHistory(ctx, tx, &request, "system", nil, event, note); err != nil {
			return err
		}
		data, err := json.Marshal(request)
		if err != nil {
			return err
		}
		if err := executionAffected(ErrConcurrentUpdate, tx.ExecContext, ctx, `UPDATE access_requests
			SET status=?,version=?,data=?,updated_at=? WHERE id=? AND version=?`,
			request.Status, request.Version, string(data), now, request.ID, expected); err != nil {
			return err
		}
		id, err := newRequestID()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO access_notifications(id,request_id,user_id,event,created_at)
			VALUES(?,?,?,?,?)`, id, request.ID, request.ApplicantID, event, now); err != nil {
			return err
		}
	}
	return nil
}
