package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rvben/werkt/internal/database"
	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/runner"
	"github.com/rvben/werkt/internal/service"
)

type leaseRow struct {
	status      string
	attempt     int
	errorText   string
	logs        string
	owner       *string
	expiresAt   *time.Time
	availableIn time.Duration
}

type runFixture struct {
	store *database.Store
	admin *pgxpool.Pool
	runID string
}

func newRunFixture(t *testing.T, ctx context.Context, maxAttempts int) runFixture {
	t.Helper()
	databaseURL := os.Getenv("WERKT_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WERKT_TEST_DATABASE_URL is not set")
	}
	dataDir := t.TempDir()
	store, err := database.Open(ctx, databaseURL, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	reset := func() {
		if _, err := admin.Exec(context.Background(), `TRUNCATE notification_deliveries, notification_events, audit_events, runs, events, triggers, revisions, automations CASCADE`); err != nil {
			t.Errorf("reset database: %v", err)
		}
	}
	reset()
	t.Cleanup(reset)

	manifest := domain.Manifest{
		APIVersion: "werkt.dev/v1", Kind: "Automation",
		Metadata:  domain.Metadata{Name: "release-example", Project: "integration"},
		Runtime:   domain.Runtime{Language: "go", Image: "alpine@sha256:" + strings.Repeat("e", 64), Command: []string{"./automation"}},
		Execution: domain.Execution{Retries: maxAttempts - 1},
	}
	contentHash := strings.Repeat("c", 64)
	artifact := filepath.Join(dataDir, "artifacts", contentHash)
	writeRetentionFixture(t, artifact)
	revisionID, err := store.Deploy(ctx, manifest, contentHash, artifact, retentionArtifactProvenance(manifest, contentHash))
	if err != nil {
		t.Fatal(err)
	}
	runID, created, err := store.EnqueueManualRun(ctx, manifest.Metadata.Name, "release-run", revisionID, json.RawMessage(`{}`), "agent:test")
	if err != nil || !created {
		t.Fatalf("enqueue created=%v err=%v", created, err)
	}
	return runFixture{store: store, admin: admin, runID: runID}
}

func (f runFixture) row(t *testing.T, ctx context.Context) leaseRow {
	t.Helper()
	var row leaseRow
	var availableIn float64
	err := f.admin.QueryRow(ctx, `
		SELECT status, attempt, error, logs, lease_owner, lease_expires_at,
			extract(epoch from available_at - now())
		FROM runs WHERE id = $1`, f.runID).Scan(
		&row.status, &row.attempt, &row.errorText, &row.logs, &row.owner, &row.expiresAt, &availableIn)
	if err != nil {
		t.Fatal(err)
	}
	row.availableIn = time.Duration(availableIn * float64(time.Second))
	return row
}

func TestFailedRunUsesDatabaseTransactionTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)
	const worker = "clock-test"
	run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
	if err != nil || run == nil {
		t.Fatalf("acquire run=%#v err=%v", run, err)
	}
	if err := fixture.store.FailRun(ctx, run.Run, worker, "", errors.New("terminal failure")); err != nil {
		t.Fatal(err)
	}
	var finishedAt, availableAt, auditedAt time.Time
	if err := fixture.admin.QueryRow(ctx, `
		SELECT r.finished_at, r.available_at, a.created_at
		FROM runs r
		JOIN audit_events a ON a.actor = 'run:' || r.id AND a.action = 'run.failed'
		WHERE r.id = $1 AND r.status = 'failed'`, run.ID).Scan(&finishedAt, &availableAt, &auditedAt); err != nil {
		t.Fatal(err)
	}
	if !finishedAt.Equal(auditedAt) || !availableAt.Equal(auditedAt) {
		t.Fatalf("finished=%s available=%s audited=%s, want the same transaction timestamp", finishedAt, availableAt, auditedAt)
	}
}

func TestRunnerCapacityPreservesOnlyAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)
	const worker = "capacity-no-retries"
	acquire := func() *domain.RunnableRun {
		t.Helper()
		run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
		if err != nil || run == nil || run.Attempt != 1 || run.MaxAttempts != 1 {
			t.Fatalf("acquire run=%#v err=%v, want the first and only attempt", run, err)
		}
		return run
	}
	refuse := func(run *domain.RunnableRun) {
		t.Helper()
		if err := fixture.store.FailRun(ctx, run.Run, worker, "", domain.ErrRunnerCapacity); err != nil {
			t.Fatal(err)
		}
		row := fixture.row(t, ctx)
		if row.status != domain.RunQueued || row.attempt != 0 || row.owner != nil || row.expiresAt != nil {
			t.Fatalf("refused run = %+v, want queued with its attempt and lease released", row)
		}
	}
	makeDue := func() {
		t.Helper()
		if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET available_at = now() WHERE id = $1`, fixture.runID); err != nil {
			t.Fatal(err)
		}
	}

	run := acquire()
	if err := fixture.store.FailRun(ctx, run.Run, "wrong-worker", "", domain.ErrRunnerCapacity); !errors.Is(err, database.ErrRunLeaseLost) {
		t.Fatalf("failure from non-owner = %v, want lease lost", err)
	}
	refuse(run)
	var deadline time.Time
	var delaySeconds float64
	var startedAt *time.Time
	if err := fixture.admin.QueryRow(ctx, `
		SELECT capacity_deadline, extract(epoch from available_at - (capacity_deadline - interval '30 minutes')), started_at
		FROM runs WHERE id = $1`, fixture.runID).Scan(&deadline, &delaySeconds, &startedAt); err != nil {
		t.Fatal(err)
	}
	if delaySeconds < 120 || delaySeconds > 150 || startedAt != nil {
		t.Fatalf("scheduled delay=%gs started=%v, want 120 to 150 seconds and no start time", delaySeconds, startedAt)
	}
	if run, err := fixture.store.AcquireRun(ctx, worker, time.Minute); err != nil || run != nil {
		t.Fatalf("acquired deferred run early: run=%#v err=%v", run, err)
	}

	makeDue()
	refuse(acquire())
	var nextDeadline time.Time
	if err := fixture.admin.QueryRow(ctx, `SELECT capacity_deadline FROM runs WHERE id = $1`, fixture.runID).Scan(&nextDeadline); err != nil {
		t.Fatal(err)
	}
	if !nextDeadline.Equal(deadline) {
		t.Fatalf("capacity deadline changed from %s to %s", deadline, nextDeadline)
	}

	if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET available_at = now(), capacity_deadline = now() + interval '30 seconds' WHERE id = $1`, fixture.runID); err != nil {
		t.Fatal(err)
	}
	refuse(acquire())
	var clamped bool
	if err := fixture.admin.QueryRow(ctx, `SELECT available_at = capacity_deadline FROM runs WHERE id = $1`, fixture.runID).Scan(&clamped); err != nil || !clamped {
		t.Fatalf("retry was not scheduled at capacity deadline: clamped=%v err=%v", clamped, err)
	}

	makeDue()
	run = acquire()
	if err := fixture.store.CompleteRun(ctx, *run, worker, "", nil, nil, domain.RunControl{}); err != nil {
		t.Fatal(err)
	}
	if row := fixture.row(t, ctx); row.status != domain.RunSucceeded || row.attempt != 1 {
		t.Fatalf("completed run = %+v, want success on the first attempt", row)
	}
}

func TestRunnerCapacityDefersAndAlertsUntilSuccessfulRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 2)
	const worker = "capacity-test"
	acquire := func() *domain.RunnableRun {
		t.Helper()
		run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
		if err != nil || run == nil {
			t.Fatalf("acquire run=%#v err=%v", run, err)
		}
		return run
	}
	run := acquire()
	revision := run.RevisionID
	enqueue := func(key string) *domain.RunnableRun {
		t.Helper()
		id, created, err := fixture.store.EnqueueManualRun(ctx, "release-example", key, revision, json.RawMessage(`{}`), "agent:test")
		if err != nil || !created {
			t.Fatalf("enqueue created=%v err=%v", created, err)
		}
		fixture.runID = id
		return acquire()
	}
	fail := func(run *domain.RunnableRun, failure error) {
		t.Helper()
		if err := fixture.store.FailRun(ctx, run.Run, worker, "", failure); err != nil {
			t.Fatal(err)
		}
	}
	makeDue := func() {
		t.Helper()
		if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET available_at = now() WHERE id = $1`, fixture.runID); err != nil {
			t.Fatal(err)
		}
	}
	expireCapacity := func() {
		t.Helper()
		if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET available_at = now(), capacity_deadline = now() - interval '1 second' WHERE id = $1`, fixture.runID); err != nil {
			t.Fatal(err)
		}
		fail(acquire(), domain.ErrRunnerCapacity)
	}
	assertEvents := func(capacity, other, recovered int) {
		t.Helper()
		var gotCapacity, gotOther, gotRecovered int
		if err := fixture.admin.QueryRow(ctx, `SELECT count(*) FILTER (WHERE payload->>'reason' = 'runner_capacity'),
			count(*) FILTER (WHERE payload->>'reason' = 'run_failed') FROM notification_events WHERE event_type = 'run.failed'`).Scan(&gotCapacity, &gotOther); err != nil {
			t.Fatal(err)
		}
		if err := fixture.admin.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'run.capacity_recovered'`).Scan(&gotRecovered); err != nil {
			t.Fatal(err)
		}
		if gotCapacity != capacity || gotOther != other || gotRecovered != recovered {
			t.Fatalf("capacity alerts=%d, other alerts=%d, recoveries=%d, want %d, %d, %d", gotCapacity, gotOther, gotRecovered, capacity, other, recovered)
		}
	}

	fail(run, domain.ErrRunnerCapacity)
	assertEvents(0, 0, 0)
	expireCapacity()
	if row := fixture.row(t, ctx); row.status != domain.RunFailed || row.attempt != 0 {
		t.Fatalf("expired run = %+v, want failure with no executed attempts", row)
	}
	var attempts int
	if err := fixture.admin.QueryRow(ctx, `SELECT (payload->>'attempts')::integer FROM notification_events
		WHERE event_type = 'run.failed' AND payload->>'runId' = $1`, fixture.runID).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("capacity alert attempts=%d err=%v, want zero attempts", attempts, err)
	}
	assertEvents(1, 0, 0)

	other := errors.New("unrelated error")
	fail(enqueue("ongoing"), other)
	makeDue()
	fail(acquire(), domain.ErrRunnerCapacity)
	if row := fixture.row(t, ctx); row.status != domain.RunQueued || row.attempt != 1 {
		t.Fatalf("capacity denial after execution failure = %+v, want queued with one attempt spent", row)
	}
	expireCapacity()
	if row := fixture.row(t, ctx); row.status != domain.RunFailed || row.attempt != 1 {
		t.Fatalf("expired run after execution failure = %+v, want failure with one attempt spent", row)
	}
	assertEvents(1, 0, 0)

	fail(enqueue("unrelated"), other)
	if row := fixture.row(t, ctx); row.status != domain.RunQueued || row.availableIn > time.Second {
		t.Fatalf("regular failure = %+v, want existing one-second retry", row)
	}
	makeDue()
	fail(acquire(), other)
	assertEvents(1, 1, 0)

	run = enqueue("recovered")
	if err := fixture.store.CompleteRun(ctx, *run, worker, "", nil, nil, domain.RunControl{}); err != nil {
		t.Fatal(err)
	}
	assertEvents(1, 1, 1)
	fail(enqueue("new-incident"), domain.ErrRunnerCapacity)
	expireCapacity()
	assertEvents(2, 1, 1)
}

func TestRunFailureIncidentWaitsForTwoFreshSuccesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 2)
	const worker = "incident-test"
	acquire := func() *domain.RunnableRun {
		t.Helper()
		run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
		if err != nil || run == nil {
			t.Fatalf("acquire run=%#v err=%v", run, err)
		}
		return run
	}
	first := acquire()
	next := func(key string) *domain.RunnableRun {
		t.Helper()
		if _, created, err := fixture.store.EnqueueManualRun(ctx, first.AutomationID, key, first.RevisionID, json.RawMessage(`{}`), "agent:test"); err != nil || !created {
			t.Fatalf("enqueue created=%v err=%v", created, err)
		}
		return acquire()
	}
	fail := func(run *domain.RunnableRun) {
		t.Helper()
		if err := fixture.store.FailRun(ctx, run.Run, worker, "private traceback", domain.ErrUpstreamAuthentication); err != nil {
			t.Fatal(err)
		}
	}
	succeed := func(run *domain.RunnableRun) {
		t.Helper()
		if err := fixture.store.CompleteRun(ctx, *run, worker, "", nil, nil, domain.RunControl{}); err != nil {
			t.Fatal(err)
		}
	}
	assertEvents := func(failures, recoveries, count int) {
		t.Helper()
		var gotFailures, gotRecoveries, gotCount int
		err := fixture.admin.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE event_type = 'run.failed'),
			       count(*) FILTER (WHERE event_type = 'run.recovered'),
			       COALESCE(max((payload->>'failureCount')::integer), 0)
			FROM notification_events WHERE payload->>'reason' = 'upstream_authentication'`,
		).Scan(&gotFailures, &gotRecoveries, &gotCount)
		if err != nil {
			t.Fatal(err)
		}
		if gotFailures != failures || gotRecoveries != recoveries || gotCount != count {
			t.Fatalf("failure/recovery events and count = %d/%d/%d, want %d/%d/%d", gotFailures, gotRecoveries, gotCount, failures, recoveries, count)
		}
	}
	alreadyRunning := next("already-running")
	fail(first)
	if row := fixture.row(t, ctx); row.status != domain.RunFailed || row.attempt != 1 {
		t.Fatalf("authentication failure retried: %+v", row)
	}
	assertEvents(1, 0, 0)
	succeed(alreadyRunning)
	ignored := next("ignored-webhook")
	if err := fixture.store.CompleteRun(ctx, *ignored, worker, "", nil, nil, domain.RunControl{SkipRecovery: true}); err != nil {
		t.Fatal(err)
	}
	succeed(next("first-healthy"))
	assertEvents(1, 0, 0)
	fail(next("flap"))
	succeed(next("second-healthy"))
	assertEvents(1, 0, 0)
	succeed(next("third-healthy"))
	assertEvents(1, 1, 2)
	fail(next("new-incident"))
	assertEvents(2, 1, 2)
}

func TestReleaseRunRequeuesTheSameAttemptForImmediatePickup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)
	run, err := fixture.store.AcquireRun(ctx, "worker-1", time.Minute)
	if err != nil || run == nil {
		t.Fatalf("acquire run=%#v err=%v", run, err)
	}

	if err := fixture.store.ReleaseRun(ctx, run.Run, "worker-1", "partial logs", "interrupted by control-plane shutdown"); err != nil {
		t.Fatal(err)
	}
	row := fixture.row(t, ctx)
	if row.status != string(domain.RunQueued) || row.attempt != 1 || row.owner != nil || row.expiresAt != nil ||
		row.availableIn > 0 || row.errorText != "interrupted by control-plane shutdown" || row.logs != "partial logs" {
		t.Fatalf("released row = %+v, want queued at attempt 1, available now, lease cleared, reason and logs kept", row)
	}

	// A single-attempt run is still picked up again: an interruption is not a
	// failure, so it cannot end the run.
	again, err := fixture.store.AcquireRun(ctx, "worker-2", time.Minute)
	if err != nil || again == nil || again.ID != run.ID || again.Attempt != 2 {
		t.Fatalf("reacquire run=%#v err=%v; want the released run as attempt 2", again, err)
	}
}

func TestReleaseRunRefusesARunTheWorkerNoLongerOwns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)
	run, err := fixture.store.AcquireRun(ctx, "worker-1", time.Minute)
	if err != nil || run == nil {
		t.Fatalf("acquire run=%#v err=%v", run, err)
	}

	err = fixture.store.ReleaseRun(ctx, run.Run, "worker-2", "", "interrupted by control-plane shutdown")
	if !errors.Is(err, database.ErrRunLeaseLost) {
		t.Fatalf("release by another worker = %v, want ErrRunLeaseLost", err)
	}
	row := fixture.row(t, ctx)
	if row.status != string(domain.RunRunning) || row.owner == nil || *row.owner != "worker-1" {
		t.Fatalf("row after refused release = %+v, want it still running under worker-1", row)
	}
}

// shutdownExecutor blocks until its run is cancelled, then spends a moment
// cleaning up, as a husker run removing its VM does, before it returns.
type shutdownExecutor struct {
	started chan struct{}
	succeed bool
	failure error
	cleaned atomic.Bool
}

func (e *shutdownExecutor) Execute(ctx context.Context, _ domain.RunnableRun) (runner.Result, error) {
	close(e.started)
	<-ctx.Done()
	time.Sleep(200 * time.Millisecond)
	e.cleaned.Store(true)
	if e.succeed {
		return runner.Result{Logs: "finished as shutdown began", Output: json.RawMessage(`{}`)}, nil
	}
	if e.failure != nil {
		return runner.Result{Logs: "failed on its own"}, e.failure
	}
	return runner.Result{Logs: "stopped by shutdown"}, ctx.Err()
}

func runWorkerUntilShutdown(t *testing.T, fixture runFixture, executor *shutdownExecutor) {
	t.Helper()
	workerContext, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.NewWorker(fixture.store, executor, "worker-1", 10*time.Millisecond).Run(workerContext)
	}()
	select {
	case <-executor.started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker never started the run")
	}
	stopWorker()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not return after shutdown")
	}
	if !executor.cleaned.Load() {
		t.Fatal("worker returned before the run finished cleaning up")
	}
}

func TestWorkerReleasesARunInterruptedByShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 3)

	runWorkerUntilShutdown(t, fixture, &shutdownExecutor{started: make(chan struct{})})

	row := fixture.row(t, ctx)
	if row.status != string(domain.RunQueued) || row.attempt != 1 || row.owner != nil || row.availableIn > 0 ||
		row.errorText != "interrupted by control-plane shutdown" || row.logs != "stopped by shutdown" {
		t.Fatalf("row after shutdown = %+v, want it released for immediate pickup, not failed or left leased", row)
	}
}

func TestWorkerRecordsARunThatSucceededAsShutdownBegan(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 3)

	runWorkerUntilShutdown(t, fixture, &shutdownExecutor{started: make(chan struct{}), succeed: true})

	row := fixture.row(t, ctx)
	if row.status != string(domain.RunSucceeded) || row.owner != nil || row.logs != "finished as shutdown began" {
		t.Fatalf("row after shutdown = %+v, want the success recorded", row)
	}
}

func TestWorkerFailsARunWhoseOwnFailureCoincidesWithShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)

	failure := errors.New("automation process failed: exit status 1")
	runWorkerUntilShutdown(t, fixture, &shutdownExecutor{started: make(chan struct{}), failure: failure})

	row := fixture.row(t, ctx)
	if row.status != string(domain.RunFailed) || row.owner != nil || row.errorText != failure.Error() || row.logs != "failed on its own" {
		t.Fatalf("row after shutdown = %+v, want the attempt's own failure recorded, not released as an interruption", row)
	}
}

func TestWorkerDefersCapacityDenialThatCoincidesWithShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)

	failure := errors.Join(domain.ErrRunnerCapacity, context.Canceled)
	runWorkerUntilShutdown(t, fixture, &shutdownExecutor{started: make(chan struct{}), failure: failure})

	row := fixture.row(t, ctx)
	if row.status != domain.RunQueued || row.attempt != 0 || row.owner != nil || row.availableIn <= 0 ||
		!strings.Contains(row.errorText, domain.ErrRunnerCapacity.Error()) {
		t.Fatalf("row after shutdown = %+v, want the capacity refusal deferred with no attempt spent", row)
	}
}
