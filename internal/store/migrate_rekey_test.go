package store

import (
	"context"
	"testing"
)

// v4LedgerNames 是 V4 线 17/18/19 的注册名原文，重键必须按 (version, name) 精确匹配。
var v4LedgerNames = []string{
	"turn delivery contract and budget observability",
	"turn token details, failure counts, approval wait and config snapshot",
	"widen turn observability json columns to long text",
}

// buildV4Migrations 构造「V4 线跑到 19」的注册表：前 16 条两线一致，
// 后三条取重排后的 24/25/26 函数但把号改回 17/18/19，名字不变。
func buildV4Migrations() []migration {
	full := migrations
	v4 := make([]migration, 0, 19)
	v4 = append(v4, full[:16]...)
	for i, legacy := range []int{17, 18, 19} {
		m := full[23+i]
		m.version = legacy
		v4 = append(v4, m)
	}
	return v4
}

func ledgerVersions(t *testing.T, s Store) map[int]string {
	t.Helper()
	rows, err := s.(*dbStore).db.Query(`SELECT version, name FROM schema_migrations`)
	if err != nil {
		t.Fatalf("读账本: %v", err)
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var v int
		var n string
		if err := rows.Scan(&v, &n); err != nil {
			t.Fatalf("扫描账本: %v", err)
		}
		out[v] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历账本: %v", err)
	}
	return out
}

// migrationName 取注册表里某号的注册名，避免在断言里手抄字面量。
func migrationName(t *testing.T, version int) string {
	t.Helper()
	for _, m := range migrations {
		if m.version == version {
			return m.name
		}
	}
	t.Fatalf("注册表里没有迁移 %d", version)
	return ""
}

// assertControlPlanePresent 逐表确认 V5 控制面 17-22 真的建出来了。
// 表名取自 migrate_v17.go … migrate_v22.go 的 tableSpec 声明。
func assertControlPlanePresent(t *testing.T, s Store) {
	t.Helper()
	for _, table := range []string{
		"tool_executions", "tool_execution_outbox",
		"executions", "execution_permits", "execution_results", "execution_events", "target_access_leases",
		"tasks", "task_targets", "task_runs", "run_checkpoints",
		"task_comments", "task_reviews", "task_shares", "task_approvals",
		"task_events", "platform_outbox", "platform_outbox_acks", "api_idempotency",
		"artifacts", "hosts", "scripts", "script_versions",
	} {
		var n int
		if err := s.(*dbStore).db.QueryRow(
			`SELECT COUNT(*) FROM ` + table + ` LIMIT 1`).Scan(&n); err != nil {
			t.Fatalf("控制面表 %s 不可查询（迁移被账本碰撞跳过）: %v", table, err)
		}
	}
}

func assertTurnObservabilityPresent(t *testing.T, s Store) {
	t.Helper()
	for _, col := range []string{
		"finish_reason", "terminal_reason", "tool_calls", "budget_window",
		"cached_tokens", "reasoning_tokens", "failure_counts", "approvals",
		"approval_wait_ms", "config_snapshot", "truncated_tools", "synonym_retries",
	} {
		if _, err := s.(*dbStore).db.Exec(
			`SELECT ` + col + ` FROM turns LIMIT 1`); err != nil {
			t.Fatalf("turns.%s 缺失: %v", col, err)
		}
	}
}

// TestMigrateRekeysV4Ledger 覆盖生产原地升级：先跑 V4 链到 19，再跑 V5 链到 26。
func TestMigrateRekeysV4Ledger(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite("file:v4-upgrade-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	full := migrations
	migrations = buildV4Migrations()
	err = s.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V4 链迁移: %v", err)
	}
	before := ledgerVersions(t, s)
	for i, name := range v4LedgerNames {
		if got := before[17+i]; got != name {
			t.Fatalf("V4 账本 %d 名字应为 %q，实为 %q", 17+i, name, got)
		}
	}

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("V5 链迁移: %v", err)
	}
	after := ledgerVersions(t, s)
	for i, name := range v4LedgerNames {
		// 重键后 17/18/19 由 V5 控制面合法占用，判据是名字不再是 V4 的。
		if got := after[17+i]; got == name {
			t.Fatalf("重键后 %d 号仍记 V4 名字 %q", 17+i, got)
		}
		if got := after[24+i]; got != name {
			t.Fatalf("重键后 %d 号名字应原样保留 %q，实为 %q", 24+i, name, got)
		}
	}
	for v := 17; v <= 23; v++ {
		want := migrationName(t, v)
		if got := after[v]; got != want {
			t.Fatalf("V5 控制面迁移 %d 应记 %q，实为 %q", v, want, got)
		}
	}
	assertControlPlanePresent(t, s)
	assertTurnObservabilityPresent(t, s)
}

// TestMigrateRekeyIdempotent 重键后再跑一次不得改号、不得重复执行。
func TestMigrateRekeyIdempotent(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite("file:v4-rekey-idem-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	full := migrations
	migrations = buildV4Migrations()
	err = s.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V4 链迁移: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("首次 V5 迁移: %v", err)
	}
	first := ledgerVersions(t, s)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("重复 V5 迁移: %v", err)
	}
	second := ledgerVersions(t, s)
	if len(first) != len(second) {
		t.Fatalf("重复迁移改变了账本行数: %d → %d", len(first), len(second))
	}
	for v, n := range first {
		if second[v] != n {
			t.Fatalf("重复迁移改变了 %d 号名字: %q → %q", v, n, second[v])
		}
	}
}

// TestMigrateRekeyPartialV4 覆盖 V4 只跑到 17/18 就停下的库。
func TestMigrateRekeyPartialV4(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite("file:v4-partial-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	full := migrations
	migrations = buildV4Migrations()[:18] // 1..16 + 17 + 18
	err = s.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V4 部分迁移: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("V5 链迁移: %v", err)
	}
	after := ledgerVersions(t, s)
	if got := after[24]; got != v4LedgerNames[0] {
		t.Fatalf("24 号名字应为 %q，实为 %q", v4LedgerNames[0], got)
	}
	if got := after[25]; got != v4LedgerNames[1] {
		t.Fatalf("25 号名字应为 %q，实为 %q", v4LedgerNames[1], got)
	}
	if got := after[26]; got != v4LedgerNames[2] {
		t.Fatalf("26 号应新执行并记 %q，实为 %q", v4LedgerNames[2], got)
	}
	assertControlPlanePresent(t, s)
	assertTurnObservabilityPresent(t, s)
}

// TestMigrateRekeyPartialV4Only17 覆盖 V4 只跑到 17 就停下的库。
func TestMigrateRekeyPartialV4Only17(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite("file:v4-only17-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	full := migrations
	migrations = buildV4Migrations()[:17] // 1..16 + 17
	err = s.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V4 部分迁移: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("V5 链迁移: %v", err)
	}
	after := ledgerVersions(t, s)
	if got := after[24]; got != v4LedgerNames[0] {
		t.Fatalf("24 号名字应为 %q，实为 %q", v4LedgerNames[0], got)
	}
	for i, want := range []string{v4LedgerNames[1], v4LedgerNames[2]} {
		if got := after[25+i]; got != want {
			t.Fatalf("%d 号应新执行并记 %q，实为 %q", 25+i, want, got)
		}
	}
	assertControlPlanePresent(t, s)
	assertTurnObservabilityPresent(t, s)
}

// TestMigrateExistingV5At23 覆盖既有 V5 测试库停在 23：重键必须完全 no-op。
func TestMigrateExistingV5At23(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite("file:v5-at23-" + randID() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("开库: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	full := migrations
	migrations = full[:23]
	err = s.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V5 链跑到 23: %v", err)
	}
	before := ledgerVersions(t, s)
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("升级到 26: %v", err)
	}
	after := ledgerVersions(t, s)
	for v, n := range before {
		if after[v] != n {
			t.Fatalf("既有 V5 库的 %d 号被重键改动: %q → %q", v, n, after[v])
		}
	}
	for i, want := range v4LedgerNames {
		if got := after[24+i]; got != want {
			t.Fatalf("%d 号应新执行并记 %q，实为 %q", 24+i, want, got)
		}
	}
	assertControlPlanePresent(t, s)
	assertTurnObservabilityPresent(t, s)
}

// TestMigrateFreshDatabaseSkipsRekey 全新库不得被重键影响。
func TestMigrateFreshDatabaseSkipsRekey(t *testing.T) {
	s := newTestStore(t)
	after := ledgerVersions(t, s)
	if len(after) != schemaVersion {
		t.Fatalf("全新库应有 26 条账本行，实为 %d", len(after))
	}
	for i, name := range v4LedgerNames {
		if got := after[24+i]; got != name {
			t.Fatalf("全新库 %d 号名字应为 %q，实为 %q", 24+i, name, got)
		}
	}
	assertControlPlanePresent(t, s)
	assertTurnObservabilityPresent(t, s)
}

// TestMigrateRekeysV4LedgerMySQL 是真机权威验收：MySQL DDL 会隐式提交，
// 重键与建表的原子性边界与 SQLite 不同，必须单独跑一遍。
func TestMigrateRekeysV4LedgerMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	ctx := context.Background()

	full := migrations
	migrations = buildV4Migrations()
	err := s.Migrate(ctx)
	migrations = full
	if err != nil {
		t.Fatalf("V4 链迁移: %v", err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("V5 链迁移: %v", err)
	}
	after := ledgerVersions(t, s)
	for i, name := range v4LedgerNames {
		if got := after[24+i]; got != name {
			t.Fatalf("重键后 %d 号名字应为 %q，实为 %q", 24+i, name, got)
		}
	}
	assertControlPlanePresent(t, s)
	assertTurnObservabilityPresent(t, s)

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("重复迁移应幂等: %v", err)
	}
}
func TestMigrateRekeysV4AuthorizationLedger(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	db := s.(*dbStore).db
	for _, pair := range [][2]int{{17, 24}, {18, 25}, {19, 26}, {20, 27}, {21, 28}, {22, 29}} {
		if _, err := db.Exec("DELETE FROM schema_migrations WHERE version=?", pair[0]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE schema_migrations SET version=? WHERE version=?", pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ledger := ledgerVersions(t, s)
	for _, v := range []int{17, 18, 19, 20, 21, 22, 27, 28, 29} {
		if ledger[v] != migrationName(t, v) {
			t.Fatalf("wrong migration %d: %s", v, ledger[v])
		}
	}
	assertControlPlanePresent(t, s)
}

func TestMigrateV410ToV5(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "sqlite", true: "mysql"}[mysql], func(t *testing.T) {
			var s Store
			if mysql {
				s = openMySQLIsolated(t)
				if err := s.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				s = newTestStore(t)
			}
			db := s.(*dbStore).db
			// Recreate the V4.1.0 migration ledger from the equivalent applied V5 schema.
			if _, err := db.Exec("DELETE FROM schema_migrations WHERE version BETWEEN 17 AND 23"); err != nil {
				t.Fatal(err)
			}
			for _, pair := range [][2]int{{24, 17}, {25, 18}, {26, 19}, {27, 20}, {28, 21}, {29, 22}, {30, 23}, {31, 24}, {32, 25}, {33, 26}, {34, 27}, {35, 28}} {
				if _, err := db.Exec("UPDATE schema_migrations SET version=? WHERE version=?", pair[1], pair[0]); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				if err := s.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			ledger := ledgerVersions(t, s)
			for _, m := range migrations {
				if ledger[m.version] != m.name {
					t.Fatalf("migration %d missing", m.version)
				}
			}
			assertControlPlanePresent(t, s)
		})
	}
}

func TestMigrateV410SchemaToV5(t *testing.T) {
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "sqlite", true: "mysql"}[mysql], func(t *testing.T) {
			var s Store
			if mysql {
				s = openMySQLIsolated(t)
			} else {
				var err error
				s, err = OpenSQLite("file:v410-upgrade-" + randID() + "?mode=memory&cache=shared")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
			}
			full := migrations
			legacy := append([]migration{}, full[:16]...)
			for i := 23; i < 35; i++ {
				m := full[i]
				m.version = i - 6
				legacy = append(legacy, m)
			}
			migrations = legacy
			err := s.Migrate(context.Background())
			migrations = full
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := s.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			ledger := ledgerVersions(t, s)
			for _, m := range full {
				if ledger[m.version] != m.name {
					t.Fatalf("migration %d missing", m.version)
				}
			}
			assertControlPlanePresent(t, s)
		})
	}
}
