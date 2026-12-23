package store

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorkloadIdentity(t *testing.T) { runWorkloadIdentity(t, newTestStore(t).(*dbStore)) }
func TestWorkloadIdentityMySQL(t *testing.T) {
	s := openMySQLIsolated(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	runWorkloadIdentity(t, s.(*dbStore))
}
func runWorkloadIdentity(t *testing.T, db *dbStore) {
	ctx := context.Background()
	hash := strings.Repeat("a", 64)
	e := WorkloadEnrollment{ID: "enroll", Principal: "spiffe://internal/api/tool-executor/worker", BootstrapHash: hash, BootstrapExpiresAt: executionNow().Add(time.Minute)}
	mustV20(t, db.CreateWorkloadEnrollment(ctx, e))
	cert := WorkloadCertificate{Fingerprint: strings.Repeat("b", 64), EnrollmentID: e.ID, ExpiresAt: executionNow().Add(time.Hour)}
	requireV19Error(t, db.RegisterWorkloadCertificate(ctx, cert, strings.Repeat("c", 64), ""), ErrWorkloadIdentityConflict)
	type outcome struct {
		fingerprint string
		err         error
	}
	results := make(chan outcome, 2)
	var workers sync.WaitGroup
	for _, fp := range []string{strings.Repeat("b", 64), strings.Repeat("d", 64)} {
		workers.Go(func() {
			copy := cert
			copy.Fingerprint = fp
			results <- outcome{fp, db.RegisterWorkloadCertificate(ctx, copy, hash, "")}
		})
	}
	workers.Wait()
	close(results)
	var enrolled string
	for result := range results {
		if result.err == nil {
			if enrolled != "" {
				t.Fatal("bootstrap consumed twice")
			}
			enrolled = result.fingerprint
		}
	}
	if enrolled == "" {
		t.Fatal("no enrollment succeeded")
	}
	active, err := db.WorkloadCertificateActive(ctx, enrolled)
	mustV20(t, err)
	if !active {
		t.Fatal("enrolled certificate inactive")
	}
	cert.Fingerprint = strings.Repeat("e", 64)
	mustV20(t, db.RegisterWorkloadCertificate(ctx, cert, "", enrolled))
	mustV20(t, db.RevokeWorkloadEnrollment(ctx, e.ID))
	mustV20(t, db.RevokeWorkloadEnrollment(ctx, e.ID))
	for _, fp := range []string{enrolled, cert.Fingerprint} {
		active, err := db.WorkloadCertificateActive(ctx, fp)
		mustV20(t, err)
		if active {
			t.Fatal("revoked certificate active")
		}
	}
	cert.Fingerprint = strings.Repeat("f", 64)
	requireV19Error(t, db.RegisterWorkloadCertificate(ctx, cert, "", enrolled), ErrWorkloadIdentityConflict)
	var count int
	mustV20(t, db.db.QueryRow("SELECT COUNT(*) FROM platform_outbox WHERE aggregate_type='workload' AND aggregate_id=?", e.ID).Scan(&count))
	if count != 1 {
		t.Fatal("revocation not idempotent")
	}
}
