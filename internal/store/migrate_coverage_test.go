package store

import (
	"context"
	"strings"
	"testing"
)

// migrationColumnLists 登记所有「给已存在的表追加或重定义列」的迁移列清单。
// 声明式建表 spec 由 longTextColumns()/bytesColumns() 单源派生覆盖，但那份派生
// 被 migrateV5（版本 5）消费，看不见后续迁移新增的列。这里补上另一半视野。
// 新增此类迁移时必须在此登记，否则门禁看不见它。
var migrationColumnLists = []struct {
	table string
	cols  []column
}{
	{"authz_grants", authzGrantColumnsV23},
	{"turns", turnColumnsV24},
	{"turns", turnColumnsV25},
	{"turns", turnWidenedColumnsV26},
}

// explicitWidenLists 登记真正执行 modifyColumn 的加宽清单。
// 只有这些清单能把一个已存在的列改成长文本类型。
var explicitWidenLists = []struct {
	table string
	cols  []column
}{
	{"turns", turnWidenedColumnsV26},
}

// finalColumnKinds 按「声明式 spec 打底、迁移清单按版本序覆盖」算出每列的最终定义。
// 声明式 spec 必须列全：schemaV1/V2/V4/V6/V13 在 migrate.go，
// schemaV19/V20/V21/V22 在各自的 migrate_vNN.go。漏一个会让门禁基线失真。
func finalColumnKinds() map[string]column {
	out := map[string]column{}
	for _, tables := range [][]tableSpec{
		schemaV1, schemaV2, schemaV4, schemaV6, schemaV13,
		schemaV19, schemaV20, schemaV21, schemaV22,
	} {
		for _, t := range tables {
			for _, c := range t.cols {
				out[t.name+"."+c.name] = c
			}
		}
	}
	for _, l := range migrationColumnLists {
		for _, c := range l.cols {
			out[l.table+"."+c.name] = c
		}
	}
	return out
}

// migrationWritePathColumns 登记「有迁移新增列的表」的写路径列清单。
// 原始 CREATE TABLE 的列由同期写下的 INSERT 覆盖，不在此登记；
// 44 表全量 INSERT 登记属 1.5 聊天写路径收口。
var migrationWritePathColumns = map[string][]string{
	"turns":        turnUpsertColumns,
	"authz_grants": authzGrantInsertColumns,
}

// TestMigrationLongColumnsAreWidened 是 Error 1406/1364 事故类的根因门禁：
// 迁移给「已存在的表」追加的列，若最终类型是长文本/二进制，就必须被某条显式加宽
// 迁移覆盖——否则升级库上它仍是 VARCHAR(191)，长载荷落库 Error 1406。
//
// 范围刻意只覆盖 migrationColumnLists：由自身迁移以 colLong 新建的表列
// （schemaV13/V19/V20/V21/V22）出生就是 MEDIUMTEXT，不需要加宽，纳进来只会产生噪声。
// 运行时 longTextColumns()/bytesColumns() 派生覆盖的是声明式老表，是另一半视野。
func TestMigrationLongColumnsAreWidened(t *testing.T) {
	derived := map[string]bool{}
	for _, ref := range longTextColumns() {
		derived[ref.table+"."+ref.col.name] = true
	}
	for _, ref := range bytesColumns() {
		derived[ref.table+"."+ref.col.name] = true
	}
	widened := map[string]bool{}
	for _, l := range explicitWidenLists {
		for _, c := range l.cols {
			widened[l.table+"."+c.name] = true
		}
	}
	final := finalColumnKinds()
	for _, l := range migrationColumnLists {
		for _, c := range l.cols {
			key := l.table + "." + c.name
			kind := final[key].kind
			if kind != colLong && kind != colBytes {
				continue
			}
			if derived[key] || widened[key] {
				continue
			}
			t.Errorf("%s 由迁移追加到已存在的表且最终类型是长文本/二进制，但既不在 "+
				"longTextColumns()/bytesColumns() 派生里，也没有显式加宽迁移覆盖："+
				"升级库上它会是 VARCHAR(191)，长载荷落库直接 Error 1406", key)
		}
	}
}

// TestMigrationRequiredColumnsAreWritten 覆盖 Error 1364 事故类：
// 迁移给已存在表新增的列，若在 MySQL 上渲染为 NOT NULL 且无 DEFAULT，
// 就必须被该表的写路径显式命名——否则 INSERT 省略它，整条语句失败，
// 在聊天交付路径上意味着整个事务回滚、本轮已产出正文一起丢。
func TestMigrationRequiredColumnsAreWritten(t *testing.T) {
	final := finalColumnKinds()
	for _, l := range migrationColumnLists {
		written := map[string]bool{}
		for _, name := range migrationWritePathColumns[l.table] {
			written[name] = true
		}
		for _, c := range l.cols {
			key := l.table + "." + c.name
			ddl := renderMySQLColumn(final[key])
			if !strings.Contains(ddl, "NOT NULL") || strings.Contains(ddl, " DEFAULT ") {
				continue
			}
			if !written[c.name] {
				t.Errorf("%s 在 MySQL 上是必填列（%s），但不在 %s 的写路径列清单里："+
					"INSERT 省略它会 Error 1364，交付事务整体回滚", key, ddl, l.table)
			}
		}
	}
}

// schemaShape 读出每表的列名与类型，作为结构指纹。
// 只覆盖 SQLite：用 sqlite_master + pragma_table_info 归一化为「列名=类型」的有序串。
// MySQL 侧的升级路径正确性由 TestMigrateRekeysV4LedgerMySQL 单独保证——
// 两个引擎的类型名不同，跨引擎指纹没有可比性，不做无意义的字符串比对。
func schemaShape(t *testing.T, s Store) map[string]string {
	t.Helper()
	db := s.(*dbStore).db
	var tables []string
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("读表清单: %v", err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			t.Fatalf("扫描表名: %v", err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历表清单: %v", err)
	}
	out := map[string]string{}
	for _, table := range tables {
		cols, err := db.Query(`SELECT name, type FROM pragma_table_info(?) ORDER BY cid`, table)
		if err != nil {
			t.Fatalf("读 %s 列: %v", table, err)
		}
		var parts []string
		for cols.Next() {
			var n, ty string
			if err := cols.Scan(&n, &ty); err != nil {
				cols.Close()
				t.Fatalf("扫描 %s 列: %v", table, err)
			}
			parts = append(parts, n+"="+ty)
		}
		cols.Close()
		if err := cols.Err(); err != nil {
			t.Fatalf("遍历 %s 列: %v", table, err)
		}
		out[table] = strings.Join(parts, ",")
	}
	return out
}

// TestUpgradePathMatchesFreshDatabase 断言「V4 跑到 19 再升级到 26」与
// 「全新库直接到 26」逐表逐列等价。这是生产原地升级路径的核心保证。
func TestUpgradePathMatchesFreshDatabase(t *testing.T) {
	ctx := context.Background()
	fresh := newTestStore(t)

	upgraded, err := OpenSQLite("file:v4-equiv-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { upgraded.Close() })
	full := migrations
	migrations = buildV4Migrations()
	err = upgraded.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V4 链迁移: %v", err)
	}
	if err := upgraded.Migrate(ctx); err != nil {
		t.Fatalf("V5 链迁移: %v", err)
	}

	freshShape := schemaShape(t, fresh)
	upgradedShape := schemaShape(t, upgraded)
	if len(freshShape) != len(upgradedShape) {
		t.Fatalf("表数量不等：全新库 %d，升级库 %d", len(freshShape), len(upgradedShape))
	}
	for table, want := range freshShape {
		got, ok := upgradedShape[table]
		if !ok {
			t.Errorf("升级库缺表 %s", table)
			continue
		}
		if got != want {
			t.Errorf("表 %s 结构不等价：\n全新库 %s\n升级库 %s", table, want, got)
		}
	}
}