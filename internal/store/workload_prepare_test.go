package store

import (
	"strings"
	"testing"
	"time"
)

func TestPrepareWorkloadPreservesConsumedAndRevokedIdentity(t *testing.T) {
	db := newTestStore(t).(*dbStore)
	ctx := t.Context()
	e := WorkloadEnrollment{ID: "runtime", Principal: "spiffe://test/api/runtime/runtime1", BootstrapHash: strings.Repeat("a", 64), BootstrapExpiresAt: executionNow().Add(time.Minute)}
	mustV20(t, db.PrepareWorkloadEnrollment(ctx, e))
	e.BootstrapExpiresAt = e.BootstrapExpiresAt.Add(time.Minute)
	mustV20(t, db.PrepareWorkloadEnrollment(ctx, e))
	wrong := e
	wrong.BootstrapHash = strings.Repeat("b", 64)
	requireV19Error(t, db.PrepareWorkloadEnrollment(ctx, wrong), ErrWorkloadIdentityConflict)
	wrong = e
	wrong.Principal = "spiffe://test/api/gateway/gateway1"
	requireV19Error(t, db.PrepareWorkloadEnrollment(ctx, wrong), ErrWorkloadIdentityConflict)
	cert := WorkloadCertificate{Fingerprint: strings.Repeat("c", 64), EnrollmentID: e.ID, ExpiresAt: executionNow().Add(time.Hour)}
	mustV20(t, db.RegisterWorkloadCertificate(ctx, cert, e.BootstrapHash, ""))
	before, err := db.GetWorkloadEnrollment(ctx, e.ID)
	mustV20(t, err)
	mustV20(t, db.PrepareWorkloadEnrollment(ctx, e))
	after, err := db.GetWorkloadEnrollment(ctx, e.ID)
	mustV20(t, err)
	if !after.ConsumedAt.Valid || before.Revision != after.Revision {
		t.Fatal("installation changed consumed identity")
	}
	requireV19Error(t, db.RegisterWorkloadCertificate(ctx, WorkloadCertificate{Fingerprint: strings.Repeat("d", 64), EnrollmentID: e.ID, ExpiresAt: executionNow().Add(time.Hour)}, e.BootstrapHash, ""), ErrWorkloadIdentityConflict)
	mustV20(t, db.RevokeWorkloadEnrollment(ctx, e.ID))
	requireV19Error(t, db.PrepareWorkloadEnrollment(ctx, e), ErrWorkloadIdentityConflict)
}
