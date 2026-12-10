package store

import (
	"context"
	"database/sql"
)

// turnColumnsV24 给 turns 补回合交付契约与预算可观测列（V4 P0 / D1、D8）。
// 旧行留空/零值：历史回合没有 finish_reason 与预算快照，不回填猜测值。
//
// 号段从 V4 的 17 改为 24：V5 的 17 已被「durable approved tool executions」占用，
// 两条线同号不同义会让生产库账本按号碰撞、V5 控制面建表被整段跳过。
// 注册名保持 V4 原文，它是账本对账的身份依据，见 migrate_rekey.go。
var turnColumnsV24 = []column{
	{name: "finish_reason", kind: colText, def: "''"},
	{name: "terminal_reason", kind: colText, def: "''"},
	{name: "tool_calls", kind: colInt, def: "0"},
	{name: "budget_window", kind: colInt, def: "0"},
	{name: "budget_output_reserve", kind: colInt, def: "0"},
	{name: "budget_input_estimate", kind: colInt, def: "0"},
	{name: "budget_input_actual", kind: colInt, def: "0"},
	{name: "budget_result_limit", kind: colInt, def: "0"},
}

func migrateV24(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, c := range turnColumnsV24 {
		if _, err := tx.ExecContext(ctx, d.addColumn("turns", c)); err != nil && !d.isDuplicateColumnErr(err) {
			return err
		}
	}
	return nil
}