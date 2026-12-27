package store

import "testing"

func TestExecutionRecovery(t *testing.T) {
	runExecutionRecovery(t, chatStoreOf(t).(*dbStore))
}
func TestExecutionRecoveryMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	runExecutionRecovery(t, db.(*dbStore))
}

func TestCanonicalExecutionClaimMySQL(t *testing.T) {
	db := openMySQLIsolated(t)
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	runCanonicalExecutionClaim(t, db.(*dbStore))
}
