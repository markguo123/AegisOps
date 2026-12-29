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
	return s.review(ctx, claim, false)
}

// ReviewAccess reuses the same authoritative checks for a claimed or running
// execution. It never issues another lease while checking an existing access.
func (s StoreStartReviewSource) ReviewAccess(ctx context.Context, claim store.CanonicalExecutionClaim) (StartReview, error) {
	return s.review(ctx, claim, true)
}

func (s StoreStartReviewSource) review(ctx context.Context, claim store.CanonicalExecutionClaim, access bool) (StartReview, error) {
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
	if claim.RunID != "" && claim.TaskID == "" && claim.ToolName == KubectlToolName && claim.ToolVersion == "1" {
		return StartReview{}, nil
	}
	approval, err := s.Store.GetApproval(ctx, claim.ApprovalID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return StartReview{}, err
	}
	var decision *store.AutoReadDecision
	if state.ApprovalKind == "auto_read" {
		source, ok := s.Store.(interface {
			GetAutoReadDecision(context.Context, string) (*store.AutoReadDecision, error)
		})
		if !ok {
			return StartReview{}, errors.New("auto read-only decision source unavailable")
		}
		decision, err = source.GetAutoReadDecision(ctx, claim.ApprovalID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return StartReview{}, err
		}
	}
	actor, err := s.Store.Users().Get(ctx, claim.ActorID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return StartReview{}, err
	}

	personalCurrent := true
	if !state.TaskID.Valid {
		source, ok := s.Store.(interface{ Sessions() store.SessionStore })
		if !ok {
			return StartReview{}, errors.New("personal execution source unavailable")
		}
		session, err := source.Sessions().Get(ctx, state.SessionID.String)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return StartReview{}, err
		}
		personalCurrent = session != nil && session.UserID == claim.ActorID
	}
	now := time.Now()
	goalCurrent := true
	if claim.GoalID != "" {
		source, ok := s.Store.(interface {
			GetGoalHead(context.Context, string) (*store.GoalHead, error)
		})
		if !ok {
			return StartReview{}, errors.New("goal head source unavailable")
		}
		head, err := source.GetGoalHead(ctx, claim.GoalID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return StartReview{}, err
		}
		goalCurrent = head != nil && head.GoalVersion == claim.GoalVersion
	}
	approvalValid := false
	approvalExpires := now
	if state.ApprovalKind == "auto_read" {
		approvalValid = decision != nil && decision.Policy == store.AutoReadPolicy && decision.ExpiresAt.After(now) &&
			decision.ExecutionID == claim.ExecutionID && decision.ActorID == claim.ActorID &&
			decision.ToolName == claim.ToolName && decision.ToolVersion == claim.ToolVersion &&
			decision.ArgumentsDigest == store.ExecutionFieldDigest(claim.Arguments) &&
			decision.TargetDigest == store.ExecutionFieldDigest(claim.Target) &&
			state.ApprovalID == claim.ApprovalID && state.ActorID == claim.ActorID
		if decision != nil {
			approvalExpires = decision.ExpiresAt
		}
	} else {
		approvalValid = approval != nil && approval.Status == "approved" && approval.ExpiresAt.After(now) &&
			state.ApprovalID == claim.ApprovalID && state.ActorID == claim.ActorID &&
			slices.Contains(approval.ExecutionIDs, claim.ExecutionID) &&
			approval.SpecDigest == claim.SpecDigest && approval.ActorID == claim.ActorID &&
			approval.GoalID == claim.GoalID && approval.GoalVersion == claim.GoalVersion &&
			state.TaskID.String == approval.TaskID && (approval.TaskID != "" || state.SessionID.String != "" && state.SessionID.String == approval.SessionID) &&
			(!state.RunID.Valid || state.RunID.String == approval.RunID)
		if approval != nil {
			approvalExpires = approval.ExpiresAt
		}
	}
	review := StartReview{
		ClaimCurrent: (state.Status == "claimed" || access && state.Status == "running") && state.ClaimGeneration == claim.Fence.Generation &&
			state.ClaimedBy.Valid && state.ClaimedBy.String == claim.Fence.WorkerID && state.LeaseUntil.Valid && state.LeaseUntil.Time.After(now),
		CancelRequested:   state.Status == "canceling" || state.Status == "canceled",
		CredentialVersion: state.CredentialVersion,
		SpecDigest:        state.SpecDigest,
		ActorActive:       actor != nil && actor.Status == "active" && personalCurrent,
		ApprovalValid:     approvalValid && goalCurrent,
	}
	if !access && s.ResolveTargetLease != nil && review.ClaimCurrent && review.ApprovalValid && review.ActorActive &&
		!review.CancelRequested && review.CredentialVersion != "" && review.CredentialVersion == claim.CredentialVersion &&
		review.SpecDigest != "" && review.SpecDigest == claim.SpecDigest {
		review.TargetLeaseRef, err = s.ResolveTargetLease(ctx, claim)
		if err != nil {
			return StartReview{}, err
		}
		now = time.Now()
		review.ClaimCurrent = state.LeaseUntil.Time.After(now)
		review.ApprovalValid = approvalExpires.After(now) && goalCurrent
	}
	return review, nil
}
