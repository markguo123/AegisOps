package agentruntime

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

const pollBackoff = time.Second

// Engine implementations used by Run must support concurrent independent claims.
type Engine interface {
	Resume(context.Context, controlclient.RunClaim, controlclient.RunCheckpoint) (Result, error)
}

type Result struct {
	// Waiting means the engine committed a waiting checkpoint and released
	// its claim. The run is resumed by a later authoritative claim.
	Waiting         bool
	Cursor          int64
	Status, Summary string
	EvidenceRefs    []string
}

type Runner struct {
	api         *controlclient.Client
	instance    string
	engine      Engine
	capability  string
	concurrency int
}

// RunnerOptions bounds the number of active claims in this process. Zero uses four.
type RunnerOptions struct{ Concurrency int }

func New(api *controlclient.Client, instance string, engine Engine, options ...RunnerOptions) (*Runner, error) {
	concurrency := 4
	if len(options) > 0 && options[0].Concurrency != 0 {
		concurrency = options[0].Concurrency
	}
	if concurrency < 2 || concurrency > 64 {
		return nil, errors.New("runtime concurrency must be between 2 and 64")
	}
	if api == nil || !workloadidentity.Identifier(instance) || engine == nil {
		return nil, errors.New("incomplete Agent Runtime configuration")
	}
	capability := "agent.v1"
	if chat, ok := engine.(*GeneralEngine); ok {
		capability = "agent.general.v1"
		if chat.API != nil {
			capability = "agent.chat.skills.v1"
		}
	}
	return &Runner{api: api, instance: instance, engine: engine, capability: capability, concurrency: concurrency}, nil
}

func (r *Runner) Run(ctx context.Context) error {
	var workers sync.WaitGroup
	// Bounded workers acquire only when they have capacity, through the same
	// transactional claim and fencing contract as Poll.
	for i := 0; i < r.concurrency; i++ {
		worker := *r
		if i == 0 && r.capability == "agent.chat.skills.v1" {
			worker.capability = "agent.general.v1"
		}
		workers.Add(1)
		go func() { defer workers.Done(); worker.runWorker(ctx) }()
	}
	workers.Wait()
	return nil
}
func (r *Runner) runWorker(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := r.Poll(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("Agent Runtime poll or run interrupted")
		}
		if err == nil && worked {
			continue
		}
		timer := time.NewTimer(pollBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Poll acquires at most one run and loads the current checkpoint before
// entering the engine. Failures leave the authoritative lease for recovery.
func (r *Runner) Poll(ctx context.Context) (bool, error) {
	claimKey := rand.Text()
	claim, err := r.api.ClaimRunWithCapability(ctx, claimKey, r.instance, 20, r.capability)
	if err != nil && ctx.Err() == nil && retryable(err) {
		claim, err = r.api.ClaimRunWithCapability(ctx, claimKey, r.instance, 20, r.capability)
	}
	if err != nil || claim == nil {
		return false, err
	}
	if !claim.LeaseUntil.After(time.Now()) {
		return true, errors.New("runtime claim already expired")
	}
	started := time.Now()
	slog.Info("Runtime run claimed", "run_id", claim.RunID, "generation", claim.ClaimGeneration)
	defer func() {
		slog.Info("Runtime run released", "run_id", claim.RunID, "generation", claim.ClaimGeneration, "elapsed_ms", time.Since(started).Milliseconds())
	}()
	runCtx, cancel := context.WithCancelCause(ctx)
	stopRenewal := make(chan struct{})
	go func() {
		defer close(stopRenewal)
		r.renew(runCtx, *claim, cancel)
	}()
	defer func() {
		cancel(nil)
		<-stopRenewal
	}()
	checkpoint, err := r.api.ReadCheckpoint(runCtx, rand.Text(), claim.RunID, claim.ClaimGeneration)
	if err != nil {
		return true, err
	}
	if runCtx.Err() != nil {
		return true, context.Cause(runCtx)
	}
	result, err := r.engine.Resume(runCtx, *claim, checkpoint)
	if err != nil && runCtx.Err() == nil {
		if chat, ok := r.engine.(*GeneralEngine); ok && claim.OwnerType == "session" {
			result, err = chat.failChat(runCtx, *claim, err)
		}
	}
	if err != nil {
		return true, err
	}
	if result.Waiting {
		return true, nil
	}
	if runCtx.Err() != nil {
		return true, context.Cause(runCtx)
	}
	if result.Cursor < checkpoint.Cursor {
		return true, errors.New("runtime completion cursor precedes recovered checkpoint")
	}
	key := rand.Text()
	_, err = r.api.CompleteRun(runCtx, key, claim.RunID, claim.ClaimGeneration, result.Cursor, result.Status, result.Summary, result.EvidenceRefs)
	if err != nil && runCtx.Err() == nil && retryable(err) {
		_, err = r.api.CompleteRun(runCtx, key, claim.RunID, claim.ClaimGeneration, result.Cursor, result.Status, result.Summary, result.EvidenceRefs)
	}
	return true, err
}

func (r *Runner) renew(ctx context.Context, claim controlclient.RunClaim, cancel context.CancelCauseFunc) {
	until := claim.LeaseUntil
	for ctx.Err() == nil {
		timer := time.NewTimer(max(0, time.Until(until)-10*time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		renewCtx, release := context.WithDeadline(ctx, until)
		lease, err := r.api.RenewRun(renewCtx, rand.Text(), claim.RunID, claim.ClaimGeneration)
		release()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			cancel(err)
			return
		}
		if lease.CancelRequested || !lease.LeaseUntil.After(until) {
			cancel(errors.New("runtime lease no longer permits execution"))
			return
		}
		until = lease.LeaseUntil
	}
}

func retryable(err error) bool {
	var failure *controlclient.APIError
	return !errors.As(err, &failure) || failure.Retryable
}
