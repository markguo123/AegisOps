//go:build ignore

// Explicit read-only probe. Never print driver errors or credentials.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/go-sql-driver/mysql"
)

func require(ok bool, message string) {
	if !ok {
		fmt.Fprintln(os.Stderr, message)
		os.Exit(1)
	}
}

func main() {
	cfg, err := mysql.ParseDSN(os.Getenv("AEGISOPS_PLATFORM_STORE_DSN"))
	require(err == nil && cfg.DBName == os.Getenv("AOPS_CHECK_DB") && cfg.Net == "tcp", "Invalid test DSN")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	db, err := sql.Open("mysql", cfg.FormatDSN())
	require(err == nil && db.PingContext(ctx) == nil, "Check dedicated database existence and permissions.")
	defer db.Close()
	var tables int
	err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Scan(&tables)
	require(err == nil, "Cannot inspect test schema")
	if tables == 0 {
		require(os.Getenv("AEGISOPS_ADMIN_PASSWORD") != "", "Empty DB: set AEGISOPS_ADMIN_PASSWORD locally")
		fmt.Println("MySQL reachable. First start will initialize empty database.")
		return
	}
	var version string
	err = db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&version)
	require(err == nil && version == os.Getenv("AOPS_CHECK_SCHEMA"), "Unexpected schema. Use an empty dedicated DB or matching test copy.")
	fmt.Println("MySQL reachable. Migration maximum matches checkout.")
}
