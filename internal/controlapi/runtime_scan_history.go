package controlapi

import (
	"context"
	"encoding/json"
	"reflect"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func sameScanScope(a, b scanread.Target) bool {
	a.History, b.History = nil, nil
	a.ScanRunID, b.ScanRunID = "", ""
	return reflect.DeepEqual(a, b)
}

func (h *Handler) bindScanHistory(ctx context.Context, target *scanread.Target, actor, session, version string) error {
	if target.Tool != "scan_cluster" {
		return nil
	}
	// Retry keeps the same frozen baseline even if a newer scan has finished.
	if old, err := h.control.Store.GetCanonicalExecution(ctx, target.ScanRunID); err == nil && old.ActorID == actor && old.SessionID == session && old.CredentialVersion == version {
		previous, err := executionworker.DecodeScanRead(old.ExecutionSpec)
		if err == nil && sameScanScope(previous, *target) {
			target.History = previous.History
			return nil
		}
	}
	source, ok := h.control.Store.(store.AggregateReadHistoryStore)
	if !ok {
		return nil
	}
	entries, err := source.ListAggregateReadHistory(ctx, actor, session)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var previous scanread.Target
		if entry.ExecutionID == target.ScanRunID || json.Unmarshal([]byte(entry.Target), &previous) != nil || !sameScanScope(previous, *target) {
			continue
		}
		var receipt struct {
			Confirmed bool `json:"confirmed"`
			ExitCode  *int `json:"exitCode"`
			Result    struct {
				Data struct {
					Findings   []model.Finding          `json:"findings"`
					Partial    bool                     `json:"partial"`
					Collection *model.CollectionQuality `json:"collection"`
				} `json:"data"`
			} `json:"resourceResult"`
		}
		if json.Unmarshal(entry.Summary, &receipt) != nil || !receipt.Confirmed || receipt.ExitCode != nil && *receipt.ExitCode != 0 || receipt.Result.Data.Partial || !receipt.Result.Data.Collection.Complete() {
			continue
		}
		target.History = &model.ScanResult{Meta: model.ScanMeta{ScanEndedAt: entry.CreatedAt.UTC().Format(time.RFC3339)}, Findings: receipt.Result.Data.Findings}
		break
	}
	return nil
}
