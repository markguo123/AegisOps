package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestV20Collaboration(t *testing.T) {
	runV20Collaboration(t, chatStoreOf(t).(*dbStore))
}

func runV20Collaboration(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	wantErr := func(err, want error) {
		t.Helper()
		if err == nil || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	}
	for _, id := range []string{"task", "other"} {
		must(db.CreateTask(ctx, TaskSpec{TaskID: id, OwnerID: "owner", Status: "pending", CompletionCriteria: "[]", Scope: "{}"}))
	}
	must(db.CreateCanonicalExecution(ctx, ExecutionSpec{ExecutionID: "exec", SessionID: "session", ExecutorType: "cluster_tool"}, "approved"))
	comment := CommentSpec{CommentID: "b", TaskID: "task", AuthorID: "author", Body: "body", ExecutionID: "exec", EvidenceRefs: `["ref"]`}
	must(db.CreateComment(ctx, comment))
	wantErr(db.CreateComment(ctx, comment), ErrExists)
	got, err := db.GetComment(ctx, "b")
	must(err)
	if got.CommentID != comment.CommentID || got.TaskID != comment.TaskID || got.AuthorID != comment.AuthorID || got.Body != comment.Body || !got.ExecutionID.Valid || got.ExecutionID.String != comment.ExecutionID || got.EvidenceRefs != comment.EvidenceRefs || got.CreatedAt.IsZero() {
		t.Fatalf("unexpected comment: %+v", got)
	}
	comment.CommentID, comment.ExecutionID, comment.EvidenceRefs = "a", "", ""
	must(db.CreateComment(ctx, comment))
	comment.CommentID, comment.ExecutionID = "missing-exec", "missing"
	wantErr(db.CreateComment(ctx, comment), ErrNotFound)
	comment.ExecutionID, comment.TaskID = "", "missing"
	wantErr(db.CreateComment(ctx, comment), ErrNotFound)
	comment.TaskID = "task"
	for _, invalid := range []string{"null", "{}", "["} {
		comment.EvidenceRefs = invalid
		wantErr(db.CreateComment(ctx, comment), nil)
	}
	execV19TestSQL(t, db, "UPDATE task_comments SET created_at=? WHERE task_id=?", got.CreatedAt, "task")
	comments, err := db.ListComments(ctx, "task")
	must(err)
	if len(comments) != 2 || comments[0].CommentID != "a" || comments[0].ExecutionID.Valid || comments[0].EvidenceRefs != "[]" || comments[1].CommentID != "b" {
		t.Fatalf("unexpected comments: %+v", comments)
	}
	execV19TestSQL(t, db, "UPDATE task_comments SET created_at=? WHERE comment_id=?", got.CreatedAt.Add(-time.Second), "b")
	comments, err = db.ListComments(ctx, "task")
	must(err)
	if len(comments) != 2 || comments[0].CommentID != "b" {
		t.Fatalf("unexpected chronological order: %+v", comments)
	}
	must(db.DeleteComment(ctx, "a"))
	wantErr(db.DeleteComment(ctx, "a"), ErrNotFound)
	_, err = db.GetComment(ctx, "a")
	wantErr(err, ErrNotFound)

	review := ReviewSpec{ReviewID: "b", TaskID: "task", ReviewerID: "reviewer", Conclusion: "verified", Reason: "reason", EvidenceRefs: `["ref"]`}
	must(db.CreateReview(ctx, review))
	stored, err := db.GetReview(ctx, "b")
	must(err)
	if stored.ReviewSpec != review || stored.CreatedAt.IsZero() {
		t.Fatalf("unexpected review: %+v", stored)
	}
	review.ReviewID, review.Conclusion, review.EvidenceRefs = "a", "partial", ""
	must(db.CreateReview(ctx, review))
	latest, err := db.GetTask(ctx, "task")
	must(err)
	second, err := db.GetReview(ctx, "a")
	must(err)
	if latest.Revision != 3 || latest.LatestReviewID != "a" || !latest.UpdatedAt.Equal(second.CreatedAt) || second.EvidenceRefs != "[]" {
		t.Fatalf("unexpected latest review: %+v / %+v", latest, second)
	}
	// The duplicate occurs after the task update inside the transaction.
	review.ReviewID = "b"
	wantErr(db.CreateReview(ctx, review), ErrExists)
	after, err := db.GetTask(ctx, "task")
	must(err)
	if after.LatestReviewID != latest.LatestReviewID || after.Revision != latest.Revision || !after.UpdatedAt.Equal(latest.UpdatedAt) {
		t.Fatalf("failed review changed task: %+v", after)
	}
	review.ReviewID, review.Conclusion = "invalid", "unknown"
	wantErr(db.CreateReview(ctx, review), nil)
	review.Conclusion, review.EvidenceRefs = "failed", "{}"
	wantErr(db.CreateReview(ctx, review), nil)
	review.EvidenceRefs, review.TaskID = "", "missing"
	wantErr(db.CreateReview(ctx, review), ErrNotFound)
	_, err = db.GetReview(ctx, "invalid")
	wantErr(err, ErrNotFound)
	execV19TestSQL(t, db, "UPDATE task_reviews SET created_at=? WHERE task_id=?", stored.CreatedAt, "task")
	reviews, err := db.ListReviews(ctx, "task")
	must(err)
	if len(reviews) != 2 || reviews[0].ReviewID != "a" || reviews[1].ReviewID != "b" {
		t.Fatalf("unexpected reviews: %+v", reviews)
	}
	execV19TestSQL(t, db, "UPDATE task_reviews SET created_at=? WHERE review_id=?", stored.CreatedAt.Add(-time.Second), "b")
	reviews, err = db.ListReviews(ctx, "task")
	must(err)
	if len(reviews) != 2 || reviews[0].ReviewID != "b" {
		t.Fatalf("unexpected chronological order: %+v", reviews)
	}

	user := &User{ID: "v20-collaboration-user", Username: "v20-collaboration-user", Status: "disabled"}
	if err := db.Users().Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Users().Delete(ctx, user.ID); err != nil {
			t.Error(err)
		}
	})
	share := ShareSpec{TaskID: "task", UserID: user.ID, GrantedBy: "owner", Rights: "read"}
	must(db.UpsertShare(ctx, share))
	original, err := db.GetShare(ctx, share.TaskID, share.UserID)
	must(err)
	if original.ShareSpec != share || original.CreatedAt.IsZero() {
		t.Fatalf("unexpected share: %+v", original)
	}
	oldTime := original.CreatedAt.Add(-time.Hour)
	execV19TestSQL(t, db, "UPDATE task_shares SET created_at=? WHERE task_id=? AND user_id=?", oldTime, share.TaskID, share.UserID)
	share.GrantedBy, share.Rights = "other-owner", "read+comment"
	must(db.UpsertShare(ctx, share))
	must(db.UpsertShare(ctx, share))
	updated, err := db.GetShare(ctx, share.TaskID, share.UserID)
	must(err)
	if updated.ShareSpec != share || !updated.CreatedAt.Equal(oldTime) {
		t.Fatalf("unexpected update: %+v", updated)
	}
	share.TaskID = "other"
	must(db.UpsertShare(ctx, share))
	byTask, err := db.ListSharesByTask(ctx, "task")
	must(err)
	byUser, err := db.ListSharesByUser(ctx, share.UserID)
	must(err)
	if len(byTask) != 1 || byTask[0] != *updated || len(byUser) != 2 || byUser[0].TaskID != "other" || byUser[1] != *updated {
		t.Fatalf("unexpected shares: %+v / %+v", byTask, byUser)
	}
	share.Rights = "write"
	wantErr(db.UpsertShare(ctx, share), nil)
	share.Rights, share.TaskID = "read", "missing"
	wantErr(db.UpsertShare(ctx, share), ErrNotFound)
	share.TaskID, share.UserID = "task", "missing"
	wantErr(db.UpsertShare(ctx, share), ErrNotFound)
	must(db.DeleteShare(ctx, "task", user.ID))
	wantErr(db.DeleteShare(ctx, "task", user.ID), ErrNotFound)
	_, err = db.GetShare(ctx, "task", user.ID)
	wantErr(err, ErrNotFound)
}

func TestExecutionStartState(t *testing.T) {
	runExecutionStartState(t, chatStoreOf(t).(*dbStore))
}

func runExecutionStartState(t *testing.T, db *dbStore) {
	cleanLedgerTables(t, db)
	ctx := context.Background()
	spec := ExecutionSpec{ExecutionID: "exec", SessionID: "session", ExecutorType: "cluster_tool", ActorID: "actor", ApprovalID: "approval", SpecDigest: "digest", CredentialVersion: "version"}
	if err := db.CreateCanonicalExecution(ctx, spec, "approved"); err != nil {
		t.Fatal(err)
	}
	state, err := db.GetExecutionStartState(ctx, spec.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "approved" || state.ClaimGeneration != 0 || state.ClaimedBy.Valid || state.LeaseUntil.Valid || state.TaskID.Valid || state.RunID.Valid || state.ActorID != spec.ActorID || state.ApprovalID != spec.ApprovalID || state.SpecDigest != spec.SpecDigest || state.CredentialVersion != spec.CredentialVersion {
		t.Fatalf("unexpected state: %+v", state)
	}
	execV19TestSQL(t, db, "UPDATE executions SET task_id=?,run_id=? WHERE execution_id=?", "task", "run", spec.ExecutionID)
	claim, err := db.ClaimCanonicalExecution(ctx, spec.ExecutorType, "worker", time.Minute)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	state, err = db.GetExecutionStartState(ctx, spec.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != "claimed" || state.ClaimGeneration != claim.Fence.Generation || !state.ClaimedBy.Valid || state.ClaimedBy.String != "worker" || !state.LeaseUntil.Valid || !state.LeaseUntil.Time.Equal(claim.LeaseUntil) || !state.TaskID.Valid || state.TaskID.String != "task" || !state.RunID.Valid || state.RunID.String != "run" {
		t.Fatalf("unexpected claimed state: %+v", state)
	}
	if _, err = db.GetExecutionStartState(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing execution: %v", err)
	}
}
