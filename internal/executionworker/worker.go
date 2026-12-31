package executionworker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	randv2 "math/rand/v2"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
)

type Store interface {
	store.CanonicalExecutionStore
	RejectCanonicalExecutionStart(context.Context, store.ExecutionFence, string) error
}

// AuthorizationChecker must verify the current state, fence, approval, actor,
// target access, credential version, spec digest and cancellation before allowing start.
type AuthorizationChecker interface {
	CheckStart(context.Context, store.CanonicalExecutionClaim) (Authorization, error)
}

type Authorization struct {
	Allowed        bool
	TargetLeaseRef string
}

// Dispatcher must honor cancellation and return only safe evidence references,
// never raw output. Any error or unconfirmed outcome means dispatch is unknown.
type Dispatcher interface {
	Dispatch(context.Context, DispatchRequest) (Outcome, error)
}

type Observer interface {
	Observe(context.Context, store.CanonicalExecutionClaim) (Reconciliation, error)
}

type Reconciliation struct {
	Observations []store.ExecutionObservation
	EvidenceRefs []string
	Conclusion   store.ReconciliationConclusion
}

type DispatchRequest struct {
	Claim  store.CanonicalExecutionClaim
	Permit store.ExecutionPermit
}

type Verification string

const (
	NotVerified Verification = "not_verified"
	GoalMet     Verification = "met"
	GoalNotMet  Verification = "not_met"
)

type Outcome struct {
	FailureStage    string
	ResourceResult  *tools.ToolResult
	NextPageToken   string
	ObservationID   string
	PodEvents       *executor.PodEventSample
	PodCandidates   *executor.PodCandidates
	ObjectStatus    *executor.ObjectStatus
	Confirmed       bool
	ExitCode        *int
	Goal            Verification
	EvidenceRefs    []string
	Stdout, Stderr  string
	OutputTruncated bool
	OutputNote      string
}

type Config struct {
	UploadOutput           func(context.Context, store.ExecutionFence, string) (string, error)
	ExecutorType, WorkerID string
	Lease                  time.Duration
	IdleInitial, IdleMax   time.Duration
}

type workerLedger interface {
	RenewCanonicalExecution(context.Context, store.ExecutionFence, time.Duration) (time.Time, error)
	SubmitExecutionResult(context.Context, store.ExecutionFence, store.ExecutionResult) (*store.ExecutionResult, error)
	SubmitExecutionReconciliation(context.Context, store.ExecutionFence, string, []store.ExecutionObservation, []string, store.ReconciliationConclusion) error
}

type executionClaimer func(context.Context, string, string, time.Duration) (*store.CanonicalExecutionClaim, error)

type executionStarter func(context.Context, store.CanonicalExecutionClaim) (*store.ExecutionPermit, error)

type Worker struct {
	store          workerLedger
	claim          executionClaimer
	start          executionStarter
	dispatcher     Dispatcher
	config         Config
	wait           func(context.Context, time.Duration) bool
	waitForRenewal func(context.Context, time.Time) bool
	random         func() float64
}

func New(ledger Store, checker AuthorizationChecker, dispatcher Dispatcher, cfg Config) (*Worker, error) {
	if ledger == nil || checker == nil {
		return nil, errors.New("invalid execution worker configuration")
	}
	return newWorker(ledger, func(ctx context.Context, executor, worker string, lease time.Duration) (*store.CanonicalExecutionClaim, error) {
		claim, err := ledger.ClaimCanonicalExecution(ctx, executor, worker, lease)
		if err == nil && claim == nil && ctx.Err() == nil {
			return ledger.ClaimExecutionRecovery(ctx, executor, worker, lease)
		}
		return claim, err
	}, func(ctx context.Context, claim store.CanonicalExecutionClaim) (*store.ExecutionPermit, error) {
		return startLocalExecution(ctx, ledger, checker, claim)
	}, dispatcher, cfg)
}

func newWorker(ledger workerLedger, claim executionClaimer, start executionStarter, dispatcher Dispatcher, cfg Config) (*Worker, error) {
	if cfg.Lease == 0 {
		cfg.Lease = 30 * time.Second
	}
	if cfg.IdleInitial == 0 {
		cfg.IdleInitial = time.Second
	}
	if cfg.IdleMax == 0 {
		cfg.IdleMax = 30 * time.Second
	}
	if ledger == nil || claim == nil || start == nil || dispatcher == nil || cfg.WorkerID == "" ||
		(cfg.ExecutorType != "cluster_tool" && cfg.ExecutorType != "sandbox" && cfg.ExecutorType != "host") ||
		cfg.Lease < 10*time.Second || cfg.Lease > 120*time.Second || cfg.IdleInitial < time.Millisecond || cfg.IdleMax < cfg.IdleInitial {
		return nil, errors.New("invalid execution worker configuration")
	}
	worker := &Worker{store: ledger, claim: claim, start: start, dispatcher: dispatcher, config: cfg, wait: wait, random: randv2.Float64}
	worker.waitForRenewal = func(ctx context.Context, until time.Time) bool { return wait(ctx, time.Until(until)-cfg.Lease/3) }
	return worker, nil
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func (w *Worker) Run(ctx context.Context) error {
	idle := w.config.IdleInitial
	for ctx.Err() == nil {
		claim, err := w.claim(ctx, w.config.ExecutorType, w.config.WorkerID, w.config.Lease)
		if ctx.Err() != nil {
			return nil
		}
		switch {
		case errors.Is(err, store.ErrExecutionClaimConflict):
			w.wait(ctx, 50*time.Millisecond+time.Duration(w.random()*float64(150*time.Millisecond)))
		case err != nil || claim == nil:
			delay := min(w.config.IdleMax, time.Duration(float64(idle)*(.8+.4*w.random())))
			w.wait(ctx, delay)
			idle += min(idle, w.config.IdleMax-idle)
		default:
			idle = w.config.IdleInitial
			if err := w.execute(ctx, *claim); errors.Is(err, store.ErrExecutionClaimConflict) && ctx.Err() == nil {
				w.wait(ctx, 50*time.Millisecond+time.Duration(w.random()*float64(150*time.Millisecond)))
			}
		}
	}
	return nil
}

func (w *Worker) execute(parent context.Context, claim store.CanonicalExecutionClaim) error {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		until := claim.LeaseUntil
		for w.waitForRenewal(ctx, until) && ctx.Err() == nil {
			renewCtx, release := context.WithDeadline(ctx, until)
			next, err := w.store.RenewCanonicalExecution(renewCtx, claim.Fence, w.config.Lease)
			release()
			if err != nil {
				cancel(store.ErrExecutionClaimConflict)
				return
			}
			until = next
		}
	}()
	var err error
	if claim.Recovery {
		err = w.reconcile(ctx, claim)
	} else {
		err = w.executeClaim(ctx, claim)
	}
	cause := context.Cause(ctx)
	cancel(nil)
	<-done
	if cause != nil {
		return cause
	}
	return err
}

func startLocalExecution(ctx context.Context, ledger Store, checker AuthorizationChecker, claim store.CanonicalExecutionClaim) (*store.ExecutionPermit, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	auth, err := checker.CheckStart(ctx, claim)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || !auth.Allowed {
		reason := "start_authorization_denied"
		if err != nil {
			reason = "start_authorization_unavailable"
		}
		return nil, safeError(ledger.RejectCanonicalExecutionStart(ctx, claim.Fence, reason), "record start rejection")
	}
	permitID, dispatchID := newID(), newID()
	if _, err := ledger.IssueExecutionPermit(ctx, claim.Fence, permitID, claim.SpecDigest, auth.TargetLeaseRef); err != nil {
		return nil, safeError(err, "issue execution permit")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	permit, err := ledger.ConsumeExecutionPermit(ctx, claim.Fence, permitID, dispatchID)
	if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrExecutionClaimConflict) && !errors.Is(err, store.ErrExecutionPermitConflict) {
		permit, err = ledger.GetExecutionPermit(ctx, permitID, dispatchID)
	}
	if err != nil {
		return nil, safeError(err, "consume execution permit")
	}
	if permit == nil || !permit.ConsumedAt.Valid || permit.DispatchID != dispatchID || permit.PermitID != permitID ||
		permit.ExecutionID != claim.ExecutionID || permit.ClaimGeneration != claim.Fence.Generation || permit.SpecDigest != claim.SpecDigest {
		return nil, errors.New("execution permit identity mismatch")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := ledger.StartCanonicalExecution(ctx, claim.Fence, permitID, dispatchID, "", ""); err != nil {
		return nil, safeError(err, "record execution start")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return permit, nil
}

func (w *Worker) executeClaim(ctx context.Context, claim store.CanonicalExecutionClaim) error {
	permit, err := w.start(ctx, claim)
	if err != nil || permit == nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	dispatchID := permit.DispatchID
	outcome, err := w.dispatcher.Dispatch(ctx, DispatchRequest{Claim: claim, Permit: *permit})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var outputRef string
	if len(outcome.Stdout)+len(outcome.Stderr) > 16<<10 {
		if w.config.UploadOutput != nil {
			if content, e := json.Marshal(map[string]string{"stdout": outcome.Stdout, "stderr": outcome.Stderr}); e == nil {
				outputRef, _ = w.config.UploadOutput(ctx, claim.Fence, store.RedactJSONPayload(string(content)))
			}
		}
		outcome.Stdout = outputPreview(outcome.Stdout)
		outcome.Stderr = outputPreview(outcome.Stderr)
		outcome.OutputTruncated = true
		if outputRef == "" {
			outcome.OutputNote = "结果超限且无法落盘，请缩小查询范围。"
		}
	}
	result := makeResult(dispatchID, outcome, err)
	result.OutputRef = outputRef
	result = w.boundResult(ctx, claim.Fence, result)
	for attempt := range 3 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err = w.store.SubmitExecutionResult(ctx, claim.Fence, result)
		if err == nil || errors.Is(err, store.ErrExecutionClaimConflict) || errors.Is(err, store.ErrExecutionResultConflict) || !retryableResult(err) || attempt == 2 {
			break
		}
		if !w.wait(ctx, time.Duration(attempt+1)*100*time.Millisecond) {
			return ctx.Err()
		}
	}
	return safeError(err, "submit execution result")
}

func (w *Worker) reconcile(ctx context.Context, claim store.CanonicalExecutionClaim) error {
	if claim.DispatchID == "" {
		return nil
	}
	result := Reconciliation{Conclusion: store.CannotDetermine, Observations: []store.ExecutionObservation{{ObservedAt: time.Now().UTC(), Source: "execution_ledger"}}}
	if observer, ok := w.dispatcher.(Observer); ok {
		if observed, err := observer.Observe(ctx, claim); err == nil {
			result = observed
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return safeError(w.store.SubmitExecutionReconciliation(ctx, claim.Fence, claim.DispatchID, result.Observations, result.EvidenceRefs, result.Conclusion), "submit reconciliation")
}

func newID() string {
	var data [16]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

func safeError(err error, operation string) error {
	if err == nil || errors.Is(err, store.ErrExecutionClaimConflict) {
		if err != nil {
			return store.ErrExecutionClaimConflict
		}
		return nil
	}
	return errors.New(operation + " failed")
}

func outputPreview(text string) string {
	for i := range text {
		if i >= 2048 {
			return text[:i]
		}
	}
	return text
}

func makeResult(dispatchID string, outcome Outcome, dispatchErr error) store.ExecutionResult {
	status := "needs_review"
	goal := NotVerified
	var exitCode *int
	var observed *executor.ObjectStatus
	var candidates *executor.PodCandidates
	var podEvents *executor.PodEventSample
	refs := []string{}
	confirmed := dispatchErr == nil && outcome.Confirmed
	if confirmed {
		exitCode = outcome.ExitCode
		observed = outcome.ObjectStatus
		candidates = outcome.PodCandidates
		podEvents = outcome.PodEvents
		if outcome.Goal == GoalMet || outcome.Goal == GoalNotMet {
			goal = outcome.Goal
		}
		refs = append(refs, outcome.EvidenceRefs...)
		switch {
		case (exitCode != nil && *exitCode != 0) || goal == GoalNotMet:
			status = "failed"
		case goal == GoalMet:
			status = "succeeded"
		}
	}
	summary, _ := json.Marshal(struct {
		FailureStage    string                   `json:"failureStage,omitempty"`
		DispatchID      string                   `json:"dispatchId"`
		Confirmed       bool                     `json:"confirmed"`
		ExitCode        *int                     `json:"exitCode"`
		Goal            Verification             `json:"goalVerification"`
		Stdout          string                   `json:"stdout,omitempty"`
		Stderr          string                   `json:"stderr,omitempty"`
		OutputTruncated bool                     `json:"outputTruncated,omitempty"`
		OutputNote      string                   `json:"outputNote,omitempty"`
		ObjectStatus    *executor.ObjectStatus   `json:"objectStatus,omitempty"`
		PodCandidates   *executor.PodCandidates  `json:"podCandidates,omitempty"`
		PodEvents       *executor.PodEventSample `json:"podEvents,omitempty"`
		ObservationID   string                   `json:"observationId,omitempty"`
		ResourceResult  *tools.ToolResult        `json:"resourceResult,omitempty"`
		NextPageToken   string                   `json:"nextPageCursor,omitempty"`
	}{FailureStage: outcome.FailureStage, DispatchID: dispatchID, Confirmed: confirmed, ExitCode: exitCode, Goal: goal, Stdout: outcome.Stdout, Stderr: outcome.Stderr, OutputTruncated: outcome.OutputTruncated, OutputNote: outcome.OutputNote, ObjectStatus: observed, PodCandidates: candidates, PodEvents: podEvents, ObservationID: outcome.ObservationID, ResourceResult: outcome.ResourceResult, NextPageToken: outcome.NextPageToken})
	evidence, _ := json.Marshal(refs)
	return store.ExecutionResult{ResultID: "dispatch-" + dispatchID, Status: status, Summary: store.RedactJSONPayload(string(summary)), EvidenceRefs: string(evidence)}
}
