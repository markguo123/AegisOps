package store

import (
	"context"
	"database/sql"
	"fmt"
)

// v4TurnMigrationRekey 记录 V4 线与 V5 线同号不同义的三条迁移。
// V4 的 17/18/19 是回合观测列，V5 的 17/18/19 是执行账本。生产库账本里
// 17/18/19 三行记的是 V4 名字，Migrate 的 `WHERE version = ?` 存在性判定
// 会认为它们已应用而整段跳过 V5 控制面建表。
var v4TurnMigrationRekey = []struct{ legacy, current int }{
	{17, 24},
	{18, 25},
	{19, 26},
	{20, 27},
	{21, 28},
	{22, 29},
}

// rekeyLegacyV4Migrations 按 (version, name) 精确匹配把 V4 账本行改号到 V5 号段。
// 只改 version：name 是生产库对账的身份依据，applied_at 是历史事实，都原样保留。
// 幂等——改号后 version 不再等于 legacy，重跑匹配 0 行。
// 全新库与已停在 V5 号段的库名字不匹配，天然 no-op。
func rekeyLegacyV4Migrations(ctx context.Context, tx *sql.Tx) error {
	for _, r := range v4TurnMigrationRekey {
		var name string
		for _, m := range migrations {
			if m.version == r.current {
				name = m.name
				break
			}
		}
		if name == "" {
			// 本二进制未注册目标号段（例如 V4 线自身只有 1..19），无从重键。
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE schema_migrations SET version=? WHERE version=? AND name=?`,
			r.current, r.legacy, name); err != nil {
			return fmt.Errorf("rekey migration %d→%d: %w", r.legacy, r.current, err)
		}
	}
	return nil
}
