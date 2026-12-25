package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestScanAccessLeaseSurvivesStoreRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "scan.db")
	first, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := first.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	grant := ScanAccessLease{ScanRunID: "scan", ClusterID: "target", ActorID: "owner",
		CredentialVersion: "version", Coverage: `{"version":1,"clusterId":"target"}`, SessionHash: "session-hash", ExpiresAt: time.Now().UTC().Add(time.Minute)}
	if err := first.(ScanAccessLeaseStore).CreateScanAccessLease(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	leases := second.(ScanAccessLeaseStore)
	got, err := leases.ActiveScanAccessLease(ctx, "scan")
	if err != nil || got.ScanRunID != grant.ScanRunID || got.ClusterID != grant.ClusterID ||
		got.ActorID != grant.ActorID || got.CredentialVersion != grant.CredentialVersion || got.Coverage != grant.Coverage || got.SessionHash != grant.SessionHash {
		t.Fatalf("durable lease: %+v err=%v", got, err)
	}
	checkScanLeaseRevocation(t, leases, grant)
}

func TestScanAccessLeaseMySQL(t *testing.T) {
	st := openMySQLIsolated(t)
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	leases := st.(ScanAccessLeaseStore)
	grant := ScanAccessLease{ScanRunID: "scan", ClusterID: "target", ActorID: "owner",
		CredentialVersion: "version", Coverage: `{"version":1,"clusterId":"target"}`, SessionHash: "session-hash", ExpiresAt: time.Now().UTC().Add(time.Minute)}
	if err := leases.CreateScanAccessLease(ctx, grant); err != nil {
		t.Fatal(err)
	}
	got, err := leases.ActiveScanAccessLease(ctx, grant.ScanRunID)
	if err != nil || got.Coverage != grant.Coverage || got.ActorID != grant.ActorID || got.SessionHash != grant.SessionHash {
		t.Fatalf("MySQL lease: %+v err=%v", got, err)
	}
	checkScanLeaseRevocation(t, leases, grant)
}

func checkScanLeaseRevocation(t *testing.T, leases ScanAccessLeaseStore, grant ScanAccessLease) {
	t.Helper()
	ctx := context.Background()
	if err := leases.CreateScanAccessLease(ctx, grant); err == nil {
		t.Fatal("an existing scan lease was replaced")
	}
	if err := leases.RevokeScanAccessLease(ctx, grant.ScanRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := leases.ActiveScanAccessLease(ctx, grant.ScanRunID); !errors.Is(err, ErrScanLeaseDenied) {
		t.Fatalf("revoked lease is still active: %v", err)
	}
}
