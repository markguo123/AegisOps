package store

import (
	"context"
	"testing"
	"time"
)

func TestV22Assets(t *testing.T) {
	runV22Assets(t, chatStoreOf(t).(*dbStore))
}

func runV22Assets(t *testing.T, db *dbStore) {
	t.Helper()
	cleanLedgerTables(t, db)
	t.Run("artifacts", func(t *testing.T) { testV22Artifacts(t, db) })
	t.Run("hosts", func(t *testing.T) { testV22Hosts(t, db) })
	t.Run("scripts", func(t *testing.T) { testV22Scripts(t, db) })
}

func testV22Artifacts(t *testing.T, db *dbStore) {
	ctx := context.Background()
	now := executionNow()
	spec := ArtifactSpec{ArtifactID: "artifact", ExecutionID: "execution", Path: "out.json",
		MediaType: "application/json", SHA256: "digest", Size: 42, ObjectRef: "objects/out",
		RetentionUntil: now}
	requireV19Error(t, db.CreateArtifact(ctx, spec), ErrNotFound)
	mustV20(t, db.CreateCanonicalExecution(ctx, ExecutionSpec{ExecutionID: "execution", TaskID: "source-task",
		RunID: "run", ExecutorType: "sandbox"}, "approved"))
	mustV20(t, db.CreateArtifact(ctx, spec))
	requireV19Error(t, db.CreateArtifact(ctx, spec), ErrExists)
	a, err := db.GetArtifact(ctx, spec.ArtifactID)
	mustV20(t, err)
	if a.ArtifactSpec.Path != spec.Path || a.Status != "pending" || !a.TaskID.Valid || a.TaskID.String != "source-task" {
		t.Fatalf("unexpected artifact: %+v", a)
	}

	requireV19Error(t, db.CompleteArtifact(ctx, spec.ArtifactID, "Digest", spec.Size), ErrArtifactConflict)
	requireV19Error(t, db.CompleteArtifact(ctx, spec.ArtifactID, spec.SHA256, spec.Size+1), ErrArtifactConflict)
	mustV20(t, db.CompleteArtifact(ctx, spec.ArtifactID, spec.SHA256, spec.Size))
	mustV20(t, db.CompleteArtifact(ctx, spec.ArtifactID, spec.SHA256, spec.Size))
	a, err = db.GetArtifact(ctx, spec.ArtifactID)
	mustV20(t, err)
	if a.Status != "complete" {
		t.Fatalf("artifact after completion: %+v", a)
	}
	requireV19Error(t, db.CompleteArtifact(ctx, spec.ArtifactID, "other", spec.Size), ErrArtifactConflict)
	mustV20(t, db.ExpireArtifact(ctx, spec.ArtifactID))
	mustV20(t, db.ExpireArtifact(ctx, spec.ArtifactID))
	requireV19Error(t, db.CompleteArtifact(ctx, spec.ArtifactID, spec.SHA256, spec.Size), ErrArtifactConflict)
	requireV19Error(t, db.ExpireArtifact(ctx, "missing"), ErrNotFound)

	for _, id := range []string{"old-expired", "old-pending", "old-complete", "future-expired"} {
		spec.ArtifactID = id
		spec.RetentionUntil = now.Add(-time.Hour)
		if id == "future-expired" {
			spec.RetentionUntil = now.Add(time.Hour)
		}
		mustV20(t, db.CreateArtifact(ctx, spec))
	}
	mustV20(t, db.ExpireArtifact(ctx, "old-expired"))
	mustV20(t, db.ExpireArtifact(ctx, "future-expired"))
	mustV20(t, db.CompleteArtifact(ctx, "old-complete", spec.SHA256, spec.Size))

	createV19Execution(t, db, "session-execution", "sandbox")
	spec.ArtifactID, spec.ExecutionID = "session-artifact", "session-execution"
	mustV20(t, db.CreateArtifact(ctx, spec))
	a, err = db.GetArtifact(ctx, spec.ArtifactID)
	mustV20(t, err)
	if a.TaskID.Valid {
		t.Fatalf("session artifact has task: %+v", a)
	}
	execV19TestSQL(t, db, "UPDATE artifacts SET created_at=? WHERE execution_id=?", now, "execution")
	for _, list := range []func() ([]Artifact, error){
		func() ([]Artifact, error) { return db.ListArtifactsByExecution(ctx, "execution") },
		func() ([]Artifact, error) { return db.ListArtifactsByTask(ctx, "source-task") },
	} {
		entries, err := list()
		mustV20(t, err)
		want := []string{"artifact", "future-expired", "old-complete", "old-expired", "old-pending"}
		if len(entries) != len(want) {
			t.Fatalf("unexpected artifact list: %+v", entries)
		}
		for i, id := range want {
			if entries[i].ArtifactID != id {
				t.Fatalf("artifact at %d = %s, want %s", i, entries[i].ArtifactID, id)
			}
		}
	}
	for _, want := range []int64{1, 1, 0} {
		count, err := db.PurgeExpiredArtifacts(ctx, now, 1)
		mustV20(t, err)
		if count != want {
			t.Fatalf("purged %d, want %d", count, want)
		}
	}
	for _, id := range []string{"artifact", "old-expired"} {
		_, err := db.GetArtifact(ctx, id)
		requireV19Error(t, err, ErrNotFound)
	}
	for _, id := range []string{"old-pending", "old-complete", "future-expired"} {
		_, err := db.GetArtifact(ctx, id)
		mustV20(t, err)
	}
}

func testV22Hosts(t *testing.T, db *dbStore) {
	ctx := context.Background()
	spec := HostSpec{HostID: "host", ClusterID: "cluster", NodeUID: "node", DisplayName: "Host"}
	mustV20(t, db.CreateHost(ctx, spec))
	requireV19Error(t, db.CreateHost(ctx, spec), ErrExists)
	host, err := db.GetHost(ctx, "host")
	mustV20(t, err)
	if host.EnrollStatus != "pending" || host.Revision != 1 || !host.ClusterID.Valid ||
		host.ClusterID.String != "cluster" || host.RevokedAt.Valid || host.LastHeartbeatAt.Valid || host.LastReceiptAt.Valid {
		t.Fatalf("unexpected host defaults: %+v", host)
	}
	spec.HostID = "other"
	requireV19Error(t, db.CreateHost(ctx, spec), ErrExists)
	spec.ClusterID = ""
	for _, id := range []string{"standalone-a", "standalone-b"} {
		spec.HostID = id
		mustV20(t, db.CreateHost(ctx, spec))
		h, err := db.GetHost(ctx, id)
		mustV20(t, err)
		if h.ClusterID.Valid {
			t.Fatalf("expected NULL cluster: %+v", h)
		}
	}
	spec.HostID, spec.ClusterID, spec.NodeUID = "other", "cluster", "other-node"
	mustV20(t, db.CreateHost(ctx, spec))
	hosts, err := db.ListHostsByCluster(ctx, "cluster")
	mustV20(t, err)
	if len(hosts) != 2 || hosts[0].HostID != "host" || hosts[1].HostID != "other" {
		t.Fatalf("unexpected cluster hosts: %+v", hosts)
	}
	requireV19Error(t, db.SetHostEnrollStatus(ctx, "host", 2, "enrolled"), ErrHostConflict)
	mustV20(t, db.SetHostEnrollStatus(ctx, "host", 1, "revoked"))
	now := executionNow()
	mustV20(t, db.RecordHostHeartbeat(ctx, "host", "1.0", now))
	mustV20(t, db.RecordHostHeartbeat(ctx, "host", "1.0", now))
	receipt := now.Add(time.Millisecond)
	mustV20(t, db.RecordHostReceipt(ctx, "host", receipt))
	requireV19Error(t, db.RecordHostHeartbeat(ctx, "missing", "1.0", now), ErrNotFound)
	requireV19Error(t, db.RecordHostReceipt(ctx, "missing", now), ErrNotFound)
	host, err = db.GetHost(ctx, "host")
	mustV20(t, err)
	if host.EnrollStatus != "revoked" || !host.RevokedAt.Valid || host.Revision != 2 || host.AgentVersion != "1.0" ||
		!host.LastHeartbeatAt.Valid || !host.LastHeartbeatAt.Time.Equal(now) ||
		!host.LastReceiptAt.Valid || !host.LastReceiptAt.Time.Equal(receipt) {
		t.Fatalf("unexpected host activity or revocation: %+v", host)
	}
	requireV19Error(t, db.UpdateHostIdentity(ctx, "host", 1, "new-node", "cert"), ErrHostConflict)
	requireV19Error(t, db.UpdateHostIdentity(ctx, "host", 2, "other-node", "cert"), ErrExists)
	mustV20(t, db.UpdateHostIdentity(ctx, "host", 2, "new-node", "cert"))
	host, err = db.GetHost(ctx, "host")
	mustV20(t, err)
	if host.EnrollStatus != "pending" || host.RevokedAt.Valid || host.Revision != 3 ||
		host.NodeUID != "new-node" || host.DeviceCertFingerprint != "cert" {
		t.Fatalf("unexpected new identity: %+v", host)
	}
}

func testV22Scripts(t *testing.T, db *dbStore) {
	ctx := context.Background()
	mustV20(t, db.CreateScript(ctx, "script", "Script", "description"))
	requireV19Error(t, db.CreateScript(ctx, "script", "Script", ""), ErrExists)
	script, err := db.GetScript(ctx, "script")
	mustV20(t, err)
	if !script.Enabled || script.LatestVersion != 0 || script.Revision != 1 {
		t.Fatalf("unexpected script defaults: %+v", script)
	}
	spec := ScriptVersionSpec{ScriptID: "script", Version: 1, ContentRef: "first", ContentSHA256: "digest", CreatedBy: "author"}
	mustV20(t, db.AddScriptVersion(ctx, spec))
	spec.Version, spec.ContentRef, spec.Runtime = 3, "third", "[]"
	mustV20(t, db.AddScriptVersion(ctx, spec))
	requireV19Error(t, db.AddScriptVersion(ctx, spec), ErrExists)
	spec.Version = 2
	requireV19Error(t, db.AddScriptVersion(ctx, spec), ErrScriptConflict)
	spec.Version, spec.ArtifactPolicy = 4, "{"
	if err := db.AddScriptVersion(ctx, spec); err == nil {
		t.Fatal("accepted invalid JSON")
	}
	spec.ArtifactPolicy = ""
	script, err = db.GetScript(ctx, "script")
	mustV20(t, err)
	if script.LatestVersion != 3 || script.Revision != 3 {
		t.Fatalf("unexpected script head: %+v", script)
	}
	requireV19Error(t, db.SetScriptEnabled(ctx, "script", 2, false), ErrScriptConflict)
	mustV20(t, db.SetScriptEnabled(ctx, "script", 3, false))
	scripts, err := db.ListScripts(ctx)
	mustV20(t, err)
	if len(scripts) != 1 || scripts[0].Enabled || scripts[0].Revision != 4 || scripts[0].LatestVersion != 3 {
		t.Fatalf("unexpected scripts: %+v", scripts)
	}
	versions, err := db.ListScriptVersions(ctx, "script")
	mustV20(t, err)
	if len(versions) != 2 || versions[0].Version != 1 || versions[1].Version != 3 ||
		versions[0].ContentRef != "first" || versions[1].ContentRef != "third" || versions[1].Runtime != "[]" {
		t.Fatalf("unexpected script versions: %+v", versions)
	}
	v, err := db.GetScriptVersion(ctx, "script", 1)
	mustV20(t, err)
	if v.Runtime != "{}" || v.DependencySpec != "{}" || v.ParameterSchema != "{}" || v.ArtifactPolicy != "{}" {
		t.Fatalf("unexpected JSON defaults: %+v", v)
	}

	// Fail after the version INSERT to prove it rolls back together with the script head.
	trigger := "CREATE TRIGGER fail_v22_script BEFORE UPDATE ON scripts FOR EACH ROW BEGIN SELECT RAISE(ABORT, 'v22 forced failure'); END"
	if db.dialect.name() == "mysql" {
		trigger = "CREATE TRIGGER fail_v22_script BEFORE UPDATE ON scripts FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'v22 forced failure'"
	}
	execV19TestSQL(t, db, "DROP TRIGGER IF EXISTS fail_v22_script")
	execV19TestSQL(t, db, trigger)
	t.Cleanup(func() { execV19TestSQL(t, db, "DROP TRIGGER IF EXISTS fail_v22_script") })
	if err := db.AddScriptVersion(ctx, spec); err == nil {
		t.Fatal("expected script head update to fail")
	}
	_, err = db.GetScriptVersion(ctx, "script", 4)
	requireV19Error(t, err, ErrNotFound)
	script, err = db.GetScript(ctx, "script")
	mustV20(t, err)
	if script.LatestVersion != 3 || script.Revision != 4 {
		t.Fatalf("failed insert changed script head: %+v", script)
	}
}
