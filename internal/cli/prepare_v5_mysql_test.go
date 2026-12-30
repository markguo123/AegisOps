package cli

import (
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestPrepareGatewayReaderMySQL(t *testing.T) {
	dsn := os.Getenv("AEGISOPS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("AEGISOPS_TEST_MYSQL_DSN is required")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal("open test MySQL")
	}
	defer admin.Close()
	schema := "aegisops_prepare_" + rand.Text()
	if _, err := admin.Exec("CREATE DATABASE `" + schema + "`"); err != nil {
		t.Fatal("create isolated schema")
	}
	defer admin.Exec("DROP DATABASE `" + schema + "`")
	cfg.DBName = schema
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway-dsn")
	if err := prepareGatewayReader(t.Context(), cfg.FormatDSN(), path, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := mysql.ParseDSN(string(data))
	if err != nil {
		t.Fatal("invalid generated reader")
	}
	defer admin.Exec("DROP USER '" + reader.User + "'@'%'")
	if reader.User == cfg.User {
		t.Fatal("Gateway reused API account")
	}
	db, err := sql.Open("mysql", string(data))
	if err != nil {
		t.Fatal("open generated reader")
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE forbidden (id INT)"); err == nil {
		t.Fatal("Gateway reader can write")
	}
	if err := prepareGatewayReader(t.Context(), cfg.FormatDSN(), path, ""); err != nil {
		t.Fatal("reader retry failed:", err)
	}
	// A broader account is rejected even when its login works.
	if _, err := admin.Exec("GRANT INSERT ON `" + schema + "`.* TO '" + reader.User + "'@'%'"); err != nil {
		t.Fatal("grant negative fixture")
	}
	if err := checkGatewayReader(t.Context(), string(data)); err == nil {
		t.Fatal("Gateway accepted a writable account")
	}
}
