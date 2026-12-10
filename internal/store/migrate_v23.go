package store

import (
	"context"
	"database/sql"
	"fmt"
)

// authzGrantColumnsV23 是授权目标扩展列。提取为包级变量供覆盖门禁枚举——
// 内联字面量无法被测试引用，会让「迁移给老表加列」逃出单源派生的视野。
var authzGrantColumnsV23 = []column{
	{name: "target_type", kind: colText, def: "'" + GrantTargetCluster + "'"},
	{name: "host_id", kind: colText, def: "''"},
}

func migrateV23(ctx context.Context, tx *sql.Tx, d dialect) error {
	for _, col := range authzGrantColumnsV23 {
		if _, err := tx.ExecContext(ctx, d.addColumn("authz_grants", col)); err != nil && !d.isDuplicateColumnErr(err) {
			return fmt.Errorf("add authz_grants.%s: %w", col.name, err)
		}
	}
	return nil
}
