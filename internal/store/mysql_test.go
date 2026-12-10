package store

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// openMySQLIsolated 给每个真机用例开一个独立 schema，用完即删。多个用例共用一个库
// 时，runAllStoreCRUD 的「全库只有这一条会话」一类断言会被别的用例写入踩掉；
// CI 门禁放开到全部 store 用例后必须逐用例隔离。
func openMySQLIsolated(t *testing.T) Store {
	t.Helper()
	dsn := os.Getenv("AEGISOPS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("AEGISOPS_TEST_MYSQL_DSN not set; skipping MySQL integration test")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse mysql dsn: %v", err)
	}
	schema := "aegisops_test_" + strings.ReplaceAll(randID(), ".", "")
	server := *cfg
	server.DBName = ""
	admin, err := sql.Open("mysql", server.FormatDSN())
	if err != nil {
		t.Fatalf("open mysql server: %v", err)
	}
	if _, err := admin.Exec("CREATE DATABASE `" + schema + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		admin.Close()
		t.Fatalf("create isolated schema: %v", err)
	}
	cfg.DBName = schema
	s, err := OpenMySQL(cfg.FormatDSN())
	if err != nil {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + schema + "`")
		admin.Close()
		t.Fatalf("open mysql: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + schema + "`")
		_ = admin.Close()
	})
	return s
}

// TestStoresMySQL 是对 MySQL 驱动的集成验证：通过环境变量
// AEGISOPS_TEST_MYSQL_DSN 传入 DSN（需 parseTime=true），未设置时跳过。
//
// 示例：
//
//	$env:AEGISOPS_TEST_MYSQL_DSN="root:pass@tcp(127.0.0.1:3306)/k8s_ai_test?parseTime=true"
//	go test ./internal/store/ -run TestStoresMySQL -v
func TestStoresMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	ctx := context.Background()
	// 迁移幂等：连续执行两次，仅记录一条迁移。
	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate mysql pass %d: %v", i, err)
		}
	}
	runAllStoreCRUD(t, s)
	db := s.(*dbStore)
	t.Run("approved execution transaction", func(t *testing.T) {
		runApprovedExecutionTransaction(t, db)
	})
	t.Run("ledger schema", func(t *testing.T) {
		runLedgerSchemaCheckMySQL(t, db)
	})
	t.Run("canonical execution claim", func(t *testing.T) {
		runCanonicalExecutionClaim(t, db)
	})
	t.Run("canonical execution permit", func(t *testing.T) {
		runCanonicalExecutionPermit(t, db)
	})
	t.Run("canonical execution progress", func(t *testing.T) {
		runCanonicalExecutionProgress(t, db)
	})
	t.Run("execution recovery", func(t *testing.T) {
		runExecutionRecovery(t, db)
	})
	t.Run("v20 active run cas", func(t *testing.T) {
		runV20ActiveRunCAS(t, db)
	})
	t.Run("v20 run claim and finish", func(t *testing.T) {
		runV20RunClaimAndFinish(t, db)
	})
	t.Run("v20 checkpoint retention", func(t *testing.T) {
		runV20CheckpointRetention(t, db)
	})
	t.Run("v20 invalid statuses", func(t *testing.T) {
		runV20InvalidStatuses(t, db)
	})
	t.Run("v20 approval lifecycle", func(t *testing.T) {
		runV20ApprovalLifecycle(t, db)
	})
	t.Run("v20 collaboration", func(t *testing.T) {
		runV20Collaboration(t, db)
	})
	t.Run("v21 ledger", func(t *testing.T) {
		runV21Ledger(t, db)
	})
	t.Run("v22 assets", func(t *testing.T) {
		runV22Assets(t, db)
	})
	t.Run("v23 authz", func(t *testing.T) {
		runV23Authz(t, db)
	})
	t.Run("execution start state", func(t *testing.T) {
		runExecutionStartState(t, db)
	})
}
