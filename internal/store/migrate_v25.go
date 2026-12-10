package store

import (
	"context"
	"database/sql"
)

// turnColumnsV25 给 turns 补 token 分项与生产指标观测列（V4 P3 D8，原 V4 迁移 18）。
// 旧行留零值/空串：历史回合没有这些事实，不回填猜测值。
// failure_counts / config_snapshot 此处先按 colText 建出，由 migrateV26 加宽为长文本。
var turnColumnsV25 = []column{
	{name: "cached_tokens", kind: colInt, def: "0"},
	{name: "reasoning_tokens", kind: colInt, def: "0"},
	{name: "failure_counts", kind: colText, def: "''"},
	{name: "approvals", kind: colInt, def: "0"},
	{name: "approval_wait_ms", kind: colInt, def: "0"},
	{name: "config_snapshot", kind: colText, def: "''"},
	{name: "truncated_tools", kind: colInt, def: "0"},
	{name: "synonym_retries", kind: colInt, def: "0"},
}

func migrateV25(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, c := range turnColumnsV25 {
		if _, err := tx.ExecContext(ctx, d.addColumn("turns", c)); err != nil && !d.isDuplicateColumnErr(err) {
			return err
		}
	}
	return nil
}