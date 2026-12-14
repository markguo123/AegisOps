package cmdplan

import "testing"

func TestPodExecReadOnlyProof(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want PodExecProof
	}{
		{"mysql select", []string{"mysql", "-e", "SELECT * FROM orders LIMIT 10"}, PodExecProofReadOnly},
		{"mysql batch show", []string{"mysql", "--batch", "-e", "show tables"}, PodExecProofReadOnly},
		{"mysql backtick identifier", []string{"mysql", "-e", "SELECT `order`, count(*) FROM t"}, PodExecProofReadOnly},
		{"mysql quoted semicolon", []string{"mysql", "-e", "SELECT 'a;b' AS v"}, PodExecProofReadOnly},
		{"mysql trailing semicolon", []string{"mysql", "-e", "SELECT 1;"}, PodExecProofReadOnly},
		{"mysql explain select", []string{"mysql", "-e", "EXPLAIN SELECT 1"}, PodExecProofReadOnly},
		{"mysql multi statement", []string{"mysql", "-e", "SELECT 1; DROP TABLE t"}, PodExecProofDenied},
		{"mysql delete", []string{"mysql", "-e", "DELETE FROM t"}, PodExecProofDenied},
		{"mysql outfile", []string{"mysql", "-e", "SELECT * FROM t INTO OUTFILE '/tmp/x'"}, PodExecProofDenied},
		{"mysql for update", []string{"mysql", "-e", "SELECT * FROM t FOR UPDATE"}, PodExecProofDenied},
		{"mysql load file", []string{"mysql", "-e", "SELECT LOAD_FILE('/etc/passwd')"}, PodExecProofDenied},
		{"mysql explain analyze dml", []string{"mysql", "-e", "EXPLAIN ANALYZE DELETE FROM t"}, PodExecProofDenied},
		{"mysql comment bypass", []string{"mysql", "-e", "SELECT 1 /*!50000 ; DROP TABLE t */"}, PodExecProofDenied},
		{"mysql password argv", []string{"mysql", "-psecret", "-e", "SELECT 1"}, PodExecProofDenied},
		{"mysql password long flag", []string{"mysql", "--password=secret", "-e", "SELECT 1"}, PodExecProofDenied},
		{"mysql init command", []string{"mysql", "--init-command=DELETE FROM t", "-e", "SELECT 1"}, PodExecProofDenied},
		{"mysql no execute", []string{"mysql", "-h", "127.0.0.1"}, PodExecProofUnprovable},
		{"mysql unknown flag", []string{"mysql", "--ssl-mode=DISABLED", "-e", "SELECT 1"}, PodExecProofUnprovable},
		{"psql select", []string{"psql", "-c", "SELECT 1"}, PodExecProofReadOnly},
		{"psql database select", []string{"psql", "-d", "orders", "-c", "select * from t"}, PodExecProofReadOnly},
		{"psql show", []string{"psql", "-c", "SHOW search_path"}, PodExecProofReadOnly},
		{"psql drop", []string{"psql", "-c", "DROP TABLE t"}, PodExecProofDenied},
		{"psql conninfo password", []string{"psql", "-d", "postgresql://u:p@db/orders", "-c", "SELECT 1"}, PodExecProofDenied},
		{"psql file", []string{"psql", "-f", "/app/query.sql"}, PodExecProofDenied},
		{"psql meta command", []string{"psql", "-c", "\\copy t to '/tmp/x'"}, PodExecProofDenied},
		{"psql no command", []string{"psql", "-d", "orders"}, PodExecProofUnprovable},
		{"redis get", []string{"redis-cli", "GET", "session:1"}, PodExecProofReadOnly},
		{"redis mget", []string{"redis-cli", "-h", "127.0.0.1", "MGET", "a", "b"}, PodExecProofReadOnly},
		{"redis info", []string{"redis-cli", "INFO", "memory"}, PodExecProofReadOnly},
		{"redis scan mode", []string{"redis-cli", "--scan", "--pattern", "user:*"}, PodExecProofReadOnly},
		{"redis set", []string{"redis-cli", "SET", "k", "v"}, PodExecProofDenied},
		{"redis flushall", []string{"redis-cli", "FLUSHALL"}, PodExecProofDenied},
		{"redis config", []string{"redis-cli", "CONFIG", "GET", "maxmemory"}, PodExecProofDenied},
		{"redis eval", []string{"redis-cli", "EVAL", "return 1", "0"}, PodExecProofDenied},
		{"redis password", []string{"redis-cli", "-a", "secret", "GET", "k"}, PodExecProofDenied},
		{"redis attached password", []string{"redis-cli", "-asecret", "GET", "k"}, PodExecProofDenied},
		{"redis unknown", []string{"redis-cli", "FOOBAR", "k"}, PodExecProofUnprovable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := PodExecReadOnlyProof(PodExecRequest{Namespace: "team", Pod: "db", Argv: tc.argv})
			if got != tc.want {
				t.Fatalf("%q: got %v (%s), want %v", tc.argv, got, reason, tc.want)
			}
		})
	}
}

func TestPodExecSQLClassificationIntegrates(t *testing.T) {
	proven := [][]string{
		{"mysql", "-e", "SELECT * FROM orders LIMIT 10"},
		{"psql", "-c", "SELECT now()"},
		{"redis-cli", "GET", "k"},
	}
	for _, argv := range proven {
		req, err := NormalizePodExec(PodExecRequest{Namespace: "team", Pod: "db", Argv: argv})
		if err != nil {
			t.Fatalf("%q rejected: %v", argv, err)
		}
		if !PodExecAutoReadOnly(req) {
			t.Fatalf("%q must be auto", argv)
		}
	}
	denied := [][]string{
		{"mysql", "-e", "SELECT 1; DROP TABLE t"},
		{"mysql", "-e", "UPDATE t SET a=1"},
		{"psql", "-c", "DELETE FROM t"},
		{"redis-cli", "FLUSHALL"},
	}
	for _, argv := range denied {
		if _, err := NormalizePodExec(PodExecRequest{Namespace: "team", Pod: "db", Argv: argv}); err == nil {
			t.Fatalf("%q must be denied", argv)
		}
	}
	approval := [][]string{
		{"mysql", "-h", "127.0.0.1"},
		{"psql", "-d", "orders"},
		{"redis-cli", "FOOBAR"},
	}
	for _, argv := range approval {
		req, err := NormalizePodExec(PodExecRequest{Namespace: "team", Pod: "db", Argv: argv})
		if err != nil {
			t.Fatalf("%q rejected: %v", argv, err)
		}
		if PodExecAutoReadOnly(req) {
			t.Fatalf("%q must not be auto", argv)
		}
	}
}
