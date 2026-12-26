package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rvben/werkt/internal/database"
	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/runner"
)

const (
	runLeaseDuration = 10 * time.Minute
	leaseRenewal     = 2 * time.Minute
	// OutcomeTimeout bounds recording how a run ended. It runs detached from
	// the worker's context, so a run that stops because the control plane is
	// shutting down is still recorded instead of left leased until expiry.
	OutcomeTimeout = 5 * time.Second

	shutdownReleaseReason = "interrupted by control-plane shutdown"
)

type Worker struct {
	store        *database.Store
	executor     runner.Executor
	id           string
	pollInterval time.Duration
}

func NewWorker(store *database.Store, executor runner.Executor, id string, pollInterval time.Duration) *Worker {
	return &Worker{store: store, executor: executor, id: id, pollInterval: pollInterval}
}

func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		if err := contained(func() error { return w.runOnce(ctx) }); err != nil && !(ctx.Err() != nil && errors.Is(err, context.Canceled)) {
			slog.Error("worker iteration failed", "worker", w.id, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) runOnce(ctx context.Context) error {
	run, err := w.store.AcquireRun(ctx, w.id, runLeaseDuration)
	if err != nil || run == nil {
		return err
	}
	slog.Info("run started", "run", run.ID, "automation", run.AutomationID, "attempt", run.Attempt)
	executionContext, cancelExecution := context.WithCancelCause(ctx)
	renewalDone := make(chan struct{})
	go w.renewLease(executionContext, cancelExecution, run.ID, renewalDone)
	var result runner.Result
	executeErr := contained(func() (err error) {
		result, err = w.executor.Execute(executionContext, *run)
		return err
	})
	// An attempt counts as interrupted only when its error comes from the
	// shutdown's cancellation. One that failed on its own is recorded as a
	// failure even if shutdown began while it was reporting it.
	capacityDenied := errors.Is(executeErr, domain.ErrRunnerCapacity)
	interrupted := ctx.Err() != nil && errors.Is(executeErr, context.Canceled) && !capacityDenied
	cancelExecution(nil)
	<-renewalDone
	if cause := context.Cause(executionContext); cause != nil && !errors.Is(cause, context.Canceled) {
		executeErr = errors.Join(executeErr, cause)
	}
	outcomeContext, cancelOutcome := context.WithTimeout(context.WithoutCancel(ctx), OutcomeTimeout)
	defer cancelOutcome()
	if interrupted {
		if err := w.store.ReleaseRun(outcomeContext, run.Run, w.id, result.Logs, shutdownReleaseReason); err != nil {
			return fmt.Errorf("release run %s interrupted by shutdown: %w", run.ID, err)
		}
		slog.Warn("run released for another attempt", "run", run.ID, "automation", run.AutomationID, "attempt", run.Attempt, "error", executeErr)
		return nil
	}
	if executeErr != nil {
		if err := w.store.FailRun(outcomeContext, run.Run, w.id, result.Logs, executeErr); err != nil {
			return err
		}
		message := "run failed"
		if capacityDenied {
			message = "runner denied capacity"
		} else if errors.Is(executeErr, domain.ErrRunnerUnreachable) {
			message = "runner unreachable"
		}
		slog.Warn(message, "run", run.ID, "automation", run.AutomationID, "error", executeErr)
		return nil
	}
	err = contained(func() error {
		return w.store.CompleteRun(outcomeContext, *run, w.id, result.Logs, result.Output, result.State, result.Control)
	})
	if err != nil {
		// These say nothing about the outcome itself. The run stays leased and
		// is repeated when the lease expires, with the state of that moment.
		if errors.Is(err, database.ErrRunLeaseLost) || errors.Is(err, database.ErrAutomationStateConflict) || database.IsTemporary(err) {
			return fmt.Errorf("record outcome of run %s: %w", run.ID, err)
		}
		// Left leased, the run would be claimed again when the lease expires
		// and repeat its side effects at every expiry, whatever its retry
		// limit. An outcome that cannot be recorded is a failed attempt.
		err = fmt.Errorf("record run outcome: %w", err)
		if failErr := w.store.FailRun(outcomeContext, run.Run, w.id, result.Logs, err); failErr != nil {
			return errors.Join(err, failErr)
		}
		slog.Warn("run failed", "run", run.ID, "automation", run.AutomationID, "error", err)
		return nil
	}
	slog.Info("run succeeded", "run", run.ID, "automation", run.AutomationID)
	return nil
}

func (w *Worker) renewLease(ctx context.Context, cancel context.CancelCauseFunc, runID string, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(leaseRenewal)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewed, err := w.store.RenewRunLease(ctx, runID, w.id, runLeaseDuration)
			if err != nil {
				slog.Error("run lease renewal failed", "worker", w.id, "run", runID, "error", err)
				continue
			}
			if !renewed {
				cancel(fmt.Errorf("run lease ownership was lost"))
				return
			}
		}
	}
}
