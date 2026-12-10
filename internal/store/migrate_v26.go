package store

import (
	"context"
	"database/sql"
	"fmt"
)

// turnWidenedColumnsV26 把 turns 上承载 JSON 文本的两列放宽到长文本（原 V4 迁移 19）。
// colText 在 MySQL 上只有 VARCHAR(191)：config_snapshot 的真实快照约 350 字符，
// failure_counts 随稳定错误码增长，超限会 Error 1406。观测字段在交付事务提交后旁路写，
// 写失败只告警不回滚本轮交付，但观测事实会整段丢失。
//
// 手写这份清单而不是复用 longTextColumns()：后者只派生声明式建表 spec，且被
// migrateV5（版本 5）消费，看不见后续迁移给老表新增的列。覆盖关系由
// migrate_coverage_test.go 的门禁强制，不靠人记。
var turnWidenedColumnsV26 = []column{
	{name: "config_snapshot", kind: colLong},
	{name: "failure_counts", kind: colLong},
}

// migrateV26 放宽 migrateV25 误用 colText 的两个 JSON 列。SQLite 的 TEXT 无长度上限，
// modifyColumn 返回空串，本迁移在 SQLite 上是空操作；MySQL 侧重复 MODIFY 同类型列
// 只是重建，可安全重跑。
func migrateV26(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, c := range turnWidenedColumnsV26 {
		q := d.modifyColumn("turns", c)
		if q == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("widen column turns.%s: %w", c.name, err)
		}
	}
	return nil
}