package executionworker

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/store"
)

type startReviewStore interface {
	GetExecutionStartState(context.Context, string) (*store.ExecutionStartState, error)
	GetApproval(context.Context, string) (*store.TaskApproval, error)
	Users() store.UserStore
}

// StoreStartReviewSource reads the execution ledger, approval and current user state.
type StoreStartReviewSource struct {
	Store              startReviewStore
	ResolveTargetLease func(context.Context, store.CanonicalExecutionClaim) (string, error)
}

var _ StartReviewSource = StoreStartReviewSource{}

func (s StoreStartReviewSource) ReviewStart(ctx context.Context, claim store.CanonicalExecutionClaim) (StartReview, error) {
	if s.Store == nil {
		return StartReview{}, errors.New("execution start review store unavailable")
	}
	state, err := s.Store.GetExecutionStartState(ctx, claim.ExecutionID)
	if errors.Is(err, store.ErrNotFound) {
		return StartReview{}, nil
	}
	if err != nil {
		return StartReview{}, err
	}
	approval, err := s.Store.GetApproval(ctx, claim.ApprovalID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return StartReview{}, err
	}
	actor, err := s.Store.Users().Get(ctx, claim.ActorID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return StartReview{}, err
	}

	now := time.Now()
	review := StartReview{
		ClaimCurrent: state.Status == "claimed" && state.ClaimGeneration == claim.Fence.Generation &&
			state.ClaimedBy.Valid && state.ClaimedBy.String == claim.Fence.WorkerID && state.LeaseUntil.Valid && state.LeaseUntil.Time.After(now),
		CancelRequested:   state.Status == "canceling" || state.Status == "canceled",
		CredentialVersion: state.CredentialVersion,
		SpecDigest:        state.SpecDigest,
		ActorActive:       actor != nil && actor.Status == "active",
		ApprovalValid: approval != nil && approval.Status == "approved" && approval.ExpiresAt.After(now) &&
			state.ApprovalID == claim.ApprovalID && state.ActorID == claim.ActorID &&
			slices.Contains(approval.ExecutionIDs, claim.ExecutionID) &&
			approval.SpecDigest == claim.SpecDigest && approval.ActorID == claim.ActorID &&
			(!state.TaskID.Valid || state.TaskID.String == approval.TaskID) &&
			(!state.RunID.Valid || state.RunID.String == approval.RunID),
	}
	if s.ResolveTargetLease != nil && review.ClaimCurrent && review.ApprovalValid && review.ActorActive &&
		!review.CancelRequested && review.CredentialVersion != "" && review.CredentialVersion == claim.CredentialVersion &&
		review.SpecDigest != "" && review.SpecDigest == claim.SpecDigest {
		review.TargetLeaseRef, err = s.ResolveTargetLease(ctx, claim)
		if err != nil {
			return StartReview{}, err
		}
		now = time.Now()
		review.ClaimCurrent = state.LeaseUntil.Time.After(now)
		review.ApprovalValid = approval.ExpiresAt.After(now)
	}
	return review, nil
}
