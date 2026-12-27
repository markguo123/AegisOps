package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/objectstore"
)

func TestExecutionOutputReferenceMySQL(t *testing.T) {
	db := openMySQLIsolated(t).(*dbStore)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Migrate(ctx))
	createV19Execution(t, db, "execution-output", "cluster_tool")
	claim := claimV19Execution(t, db, "cluster_tool", "worker")
	execV19TestSQL(t, db, "UPDATE executions SET status='running' WHERE execution_id=?", claim.Fence.ExecutionID)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("payload")))
	ref := objectstore.Ref{Key: "k8sai/exports/execution-output/" + digest + ".txt", SHA256: digest, Size: 7, MediaType: "text/plain"}
	wrong := claim.Fence
	wrong.Generation++
	requireV19Error(t, db.PinExecutionOutput(ctx, wrong, "output-fixture", ref, "dir"), ErrExecutionClaimConflict)
	must(db.PinExecutionOutput(ctx, claim.Fence, "output-fixture", ref, "dir"))
	must(db.PinExecutionOutput(ctx, claim.Fence, "output-fixture", ref, "dir"))
	var refs int
	must(db.db.QueryRowContext(ctx, "SELECT ref_count FROM objects WHERE blob_key=?", ref.Key).Scan(&refs))
	if refs != 1 {
		t.Fatalf("retry pinned object %d times", refs)
	}
	base := ExecutionResult{ResultID: "result", Status: "succeeded", Summary: "{}", EvidenceRefs: "[]", OutputRef: "missing"}
	_, err := db.SubmitExecutionResult(ctx, claim.Fence, base)
	requireV19Error(t, err, ErrExecutionResultConflict)
	base.OutputRef = "output-fixture"
	out, err := db.SubmitExecutionResult(ctx, claim.Fence, base)
	must(err)
	if out.OutputRef != base.OutputRef {
		t.Fatalf("missing result reference: %+v", out)
	}
	artifact, err := db.GetArtifact(ctx, out.OutputRef)
	must(err)
	if artifact.ObjectRef != ref.Key || artifact.ExecutionID != claim.ExecutionID {
		t.Fatalf("incorrect stored artifact: %+v", artifact)
	}
	must(db.ExpireExecutionOutputs(ctx, time.Now().UTC().Add(8*24*time.Hour)))
	must(db.db.QueryRowContext(ctx, "SELECT ref_count FROM objects WHERE blob_key=?", ref.Key).Scan(&refs))
	if refs != 0 {
		t.Fatalf("expired output holds %d object refs", refs)
	}
}
