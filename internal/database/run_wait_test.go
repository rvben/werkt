package database_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/database"
	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/runner"
	"github.com/rvben/werkt/internal/service"
)

var errUnreachable = fmt.Errorf("%w: connection refused", domain.ErrRunnerUnreachable)

// waitReasons reads why the run waits from every place that reports it.
func (f runFixture) waitReasons(t *testing.T, ctx context.Context) map[string]string {
	t.Helper()
	run, err := f.store.GetRun(ctx, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.store.ListRunSummariesPage(ctx, "", "", database.ListCursor{}, 10)
	if err != nil || len(page) != 1 {
		t.Fatalf("run page = %+v, %v", page, err)
	}
	runs, err := f.store.ListRunsFiltered(ctx, "", "", 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	automations, err := f.store.ListAutomations(ctx, database.AutomationFilter{})
	if err != nil || len(automations) != 1 || automations[0].LatestRun == nil {
		t.Fatalf("automations = %+v, %v", automations, err)
	}
	automation, err := f.store.GetAutomation(ctx, run.AutomationID)
	if err != nil || automation.LatestRun == nil {
		t.Fatalf("automation = %+v, %v", automation, err)
	}
	return map[string]string{
		"run": run.WaitReason, "run page": page[0].WaitReason, "run list": runs[0].WaitReason,
		"automation list": automations[0].LatestRun.WaitReason, "automation": automation.LatestRun.WaitReason,
	}
}

func (f runFixture) assertWaitReason(t *testing.T, ctx context.Context, want string) {
	t.Helper()
	for place, got := range f.waitReasons(t, ctx) {
		if got != want {
			t.Errorf("%s reports wait reason %q, want %q", place, got, want)
		}
	}
}

func (f runFixture) exec(t *testing.T, ctx context.Context, sql string) {
	t.Helper()
	if _, err := f.admin.Exec(ctx, sql, f.runID); err != nil {
		t.Fatal(err)
	}
}

// timeLeft reads how long the run may still wait.
func (f runFixture) timeLeft(t *testing.T, ctx context.Context, column string) time.Duration {
	t.Helper()
	var seconds float64
	if err := f.admin.QueryRow(ctx, `SELECT extract(epoch from `+column+` - now()) FROM runs WHERE id = $1`, f.runID).Scan(&seconds); err != nil {
		t.Fatal(err)
	}
	return time.Duration(seconds * float64(time.Second))
}

func TestUnreachableRunnerPreservesOnlyAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 1)
	const worker = "unreachable-no-retries"
	acquire := func(lost bool) *domain.RunnableRun {
		t.Helper()
		run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
		if err != nil || run == nil || run.Attempt != 1 || run.LostRunner != lost {
			t.Fatalf("acquire run=%#v err=%v, want the first attempt with lostRunner=%v", run, err, lost)
		}
		fixture.assertWaitReason(t, ctx, "")
		return run
	}

	run := acquire(false)
	if err := fixture.store.FailRun(ctx, run.Run, "wrong-worker", "", errUnreachable); !errors.Is(err, database.ErrRunLeaseLost) {
		t.Fatalf("failure from non-owner = %v, want lease lost", err)
	}
	if err := fixture.store.FailRun(ctx, run.Run, worker, "", errUnreachable); err != nil {
		t.Fatal(err)
	}
	row := fixture.row(t, ctx)
	if row.status != domain.RunQueued || row.attempt != 0 || row.owner != nil || row.expiresAt != nil {
		t.Fatalf("waiting run = %+v, want queued with its attempt and lease released", row)
	}
	if row.availableIn < 10*time.Second || row.availableIn > 30*time.Second {
		t.Fatalf("next check in %s, want 15 to 30 seconds", row.availableIn)
	}
	fixture.assertWaitReason(t, ctx, domain.WaitRunnerUnreachable)
	if run, err := fixture.store.AcquireRun(ctx, worker, time.Minute); err != nil || run != nil {
		t.Fatalf("acquired waiting run early: run=%#v err=%v", run, err)
	}

	fixture.exec(t, ctx, `UPDATE runs SET available_at = now() WHERE id = $1`)
	run = acquire(true)
	if err := fixture.store.CompleteRun(ctx, *run, worker, "", nil, nil, domain.RunControl{}); err != nil {
		t.Fatal(err)
	}
	if row := fixture.row(t, ctx); row.status != domain.RunSucceeded || row.attempt != 1 {
		t.Fatalf("completed run = %+v, want success on the first attempt", row)
	}
	fixture.assertWaitReason(t, ctx, "")
}

// An ordinary retry is not a wait: its automation may have run.
func TestFailedAttemptIsNotReportedAsWaiting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 2)
	const worker = "ordinary-retry"
	run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
	if err != nil || run == nil {
		t.Fatalf("acquire run=%#v err=%v", run, err)
	}
	if err := fixture.store.FailRun(ctx, run.Run, worker, "", errors.New("automation failed")); err != nil {
		t.Fatal(err)
	}
	fixture.assertWaitReason(t, ctx, "")
	fixture.exec(t, ctx, `UPDATE runs SET available_at = now() WHERE id = $1`)
	run, err = fixture.store.AcquireRun(ctx, worker, time.Minute)
	if err != nil || run == nil || run.Attempt != 2 || run.LostRunner {
		t.Fatalf("acquire run=%#v err=%v, want a second attempt that did not wait", run, err)
	}
}

// A runner that refuses for lack of capacity has prepared nothing. Only an
// attempt that lost its runner can have left something there, and it stays so
// when the runner answers again and is full.
func TestOnlyAnAttemptThatLostItsRunnerIsReported(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 3)
	const worker = "lost-runner"
	for step, claim := range []struct {
		attempt int
		lost    bool
		failure error
	}{
		{1, false, domain.ErrRunnerCapacity},
		{1, false, errUnreachable},
		{1, true, domain.ErrRunnerCapacity},
		{1, true, errors.New("automation failed")},
		{2, false, domain.ErrRunnerCapacity},
		{2, false, errUnreachable},
		{2, true, errors.New("automation failed")},
	} {
		fixture.exec(t, ctx, `UPDATE runs SET available_at = now() WHERE id = $1`)
		run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
		if err != nil || run == nil || run.Attempt != claim.attempt || run.LostRunner != claim.lost {
			t.Fatalf("claim %d: run=%#v err=%v, want attempt %d with lostRunner=%v", step, run, err, claim.attempt, claim.lost)
		}
		if err := fixture.store.FailRun(ctx, run.Run, worker, "", claim.failure); err != nil {
			t.Fatal(err)
		}
	}
}

// The time a run may wait for capacity and the time it may wait for a connection
// are counted apart, each from the first time the attempt had to.
func TestRunWaitsForItsRunnerUntilADeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 3)
	const worker = "wait-deadline"
	refuse := func(failure error) {
		t.Helper()
		fixture.exec(t, ctx, `UPDATE runs SET available_at = now() WHERE id = $1`)
		run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
		if err != nil || run == nil {
			t.Fatalf("acquire run=%#v err=%v", run, err)
		}
		if err := fixture.store.FailRun(ctx, run.Run, worker, "", failure); err != nil {
			t.Fatal(err)
		}
	}
	assertLeft := func(column string, want time.Duration) {
		t.Helper()
		if left := fixture.timeLeft(t, ctx, column); left < want-time.Minute || left > want {
			t.Fatalf("%s leaves %s, want %s", column, left, want)
		}
	}

	refuse(errUnreachable)
	assertLeft("unreachable_deadline", 30*time.Minute)
	fixture.exec(t, ctx, `UPDATE runs SET unreachable_deadline = unreachable_deadline - interval '20 minutes' WHERE id = $1`)
	refuse(domain.ErrRunnerCapacity)
	fixture.assertWaitReason(t, ctx, domain.WaitRunnerCapacity)
	assertLeft("capacity_deadline", 30*time.Minute)
	assertLeft("unreachable_deadline", 10*time.Minute)
	fixture.exec(t, ctx, `UPDATE runs SET capacity_deadline = capacity_deadline - interval '25 minutes' WHERE id = $1`)
	refuse(errUnreachable)
	fixture.assertWaitReason(t, ctx, domain.WaitRunnerUnreachable)
	assertLeft("capacity_deadline", 5*time.Minute)
	assertLeft("unreachable_deadline", 10*time.Minute)

	fixture.exec(t, ctx, `UPDATE runs SET unreachable_deadline = now() + interval '5 seconds' WHERE id = $1`)
	refuse(errUnreachable)
	if row := fixture.row(t, ctx); row.status != domain.RunQueued || row.availableIn > 5*time.Second {
		t.Fatalf("run near its deadline = %+v, want a last check at the deadline", row)
	}
	fixture.exec(t, ctx, `UPDATE runs SET unreachable_deadline = now() - interval '1 second' WHERE id = $1`)
	refuse(errUnreachable)
	row := fixture.row(t, ctx)
	if row.status != domain.RunFailed || row.attempt != 0 || !strings.HasPrefix(row.errorText, "runner wait expired: ") {
		t.Fatalf("expired run = %+v, want failure without an attempt spent", row)
	}
	fixture.assertWaitReason(t, ctx, "")
	var notifications int
	var reason string
	if err := fixture.admin.QueryRow(ctx, `SELECT count(*), COALESCE(min(payload->>'reason'), '') FROM notification_events
		WHERE event_type = 'run.failed'`).Scan(&notifications, &reason); err != nil {
		t.Fatal(err)
	}
	if notifications != 1 || reason != "runner_unreachable" {
		t.Fatalf("notifications = %d with reason %q, want one about the unreachable runner", notifications, reason)
	}
}

// After a rollback an earlier release serves the same database. Its claims do
// not mention the wait reason, which still has to end with the wait.
func TestWaitReasonEndsWhenTheClaimDoesNotKnowIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 3)
	const worker = "earlier-release"
	run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
	if err != nil || run == nil {
		t.Fatalf("acquire run=%#v err=%v", run, err)
	}
	if err := fixture.store.FailRun(ctx, run.Run, worker, "", errUnreachable); err != nil {
		t.Fatal(err)
	}
	fixture.exec(t, ctx, `UPDATE runs SET logs = 'still waiting' WHERE id = $1`)
	fixture.assertWaitReason(t, ctx, domain.WaitRunnerUnreachable)

	fixture.exec(t, ctx, `UPDATE runs SET status = 'running', attempt = attempt + 1 WHERE id = $1`)
	fixture.assertWaitReason(t, ctx, "")
	fixture.exec(t, ctx, `UPDATE runs SET status = 'queued', available_at = now() WHERE id = $1`)
	fixture.assertWaitReason(t, ctx, "")
	run, err = fixture.store.AcquireRun(ctx, worker, time.Minute)
	if err != nil || run == nil || run.Attempt != 2 || run.LostRunner {
		t.Fatalf("acquire run=%#v err=%v, want a second attempt that did not wait", run, err)
	}
}

// A wait ends once its attempt starts. A later attempt that finds the runner
// gone waits for its own 30 minutes, however long the earlier one ran.
func TestLaterAttemptWaitsForItsOwnDeadline(t *testing.T) {
	for _, wait := range []struct {
		deadline string
		err      error
	}{{"capacity_deadline", domain.ErrRunnerCapacity}, {"unreachable_deadline", errUnreachable}} {
		t.Run(wait.deadline, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			fixture := newRunFixture(t, ctx, 3)
			const worker = "later-attempt"
			fail := func(attempt int, failure error) {
				t.Helper()
				fixture.exec(t, ctx, `UPDATE runs SET available_at = now() WHERE id = $1`)
				run, err := fixture.store.AcquireRun(ctx, worker, time.Minute)
				if err != nil || run == nil || run.Attempt != attempt {
					t.Fatalf("acquire run=%#v err=%v, want attempt %d", run, err, attempt)
				}
				if err := fixture.store.FailRun(ctx, run.Run, worker, "", failure); err != nil {
					t.Fatal(err)
				}
			}
			fail(1, wait.err)
			fixture.exec(t, ctx, `UPDATE runs SET `+wait.deadline+` = now() - interval '1 second' WHERE id = $1`)
			fail(1, errors.New("automation failed after its wait"))
			fail(2, wait.err)

			left := fixture.timeLeft(t, ctx, wait.deadline)
			if row := fixture.row(t, ctx); row.status != domain.RunQueued || row.attempt != 1 || left < 29*time.Minute || left > 30*time.Minute {
				t.Fatalf("second attempt = %+v with %s left to wait, want it queued with 30 minutes", row, left)
			}
		})
	}
}

// tunnelledHusker stands in for a husker behind a connection that can go down.
type tunnelledHusker struct {
	t              *testing.T
	mu             sync.Mutex
	down           bool
	refused        int
	automationRuns int
}

func (h *tunnelledHusker) setDown(down bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.down = down
}

func (h *tunnelledHusker) counts() (refused, automationRuns int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refused, h.automationRuns
}

func (h *tunnelledHusker) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	var body struct {
		Name      string `json:"name"`
		Reference string `json:"reference"`
		Command   string `json:"command"`
		Data      string `json:"data"`
	}
	if request.Method == http.MethodPost {
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			h.t.Errorf("decode request: %v", err)
		}
	}
	answer := func(status int, value any) {
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(status)
		if err := json.NewEncoder(response).Encode(value); err != nil {
			h.t.Errorf("encode response: %v", err)
		}
	}
	switch {
	case request.URL.Path == "/v1/images/import-oci":
		answer(http.StatusCreated, map[string]string{"name": body.Name, "source_path": "oci://" + body.Reference})
	case strings.HasPrefix(request.URL.Path, "/v1/images/"):
		answer(http.StatusNotFound, map[string]string{"kind": "image_not_found"})
	case request.Method == http.MethodDelete:
		answer(http.StatusNotFound, map[string]string{"kind": "vm_not_found"})
	case request.URL.Path == "/v1/vms":
		response.WriteHeader(http.StatusCreated)
	case path.Base(request.URL.Path) == "ready":
		answer(http.StatusOK, map[string]any{"ready": true})
	case strings.HasSuffix(request.URL.Path, "/files/write"):
		data, err := base64.StdEncoding.DecodeString(body.Data)
		if err != nil {
			h.t.Errorf("decode file: %v", err)
		}
		answer(http.StatusOK, map[string]any{"bytes_written": len(data)})
	case strings.HasSuffix(request.URL.Path, "/files/read"):
		answer(http.StatusOK, map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("{}")), "size": 2, "total_size": 2})
	case strings.HasSuffix(request.URL.Path, "/exec"):
		if body.Command == "./automation" {
			h.mu.Lock()
			h.automationRuns++
			h.mu.Unlock()
		}
		answer(http.StatusOK, map[string]any{"exit_code": 0})
	default:
		h.t.Errorf("unexpected request %s %s", request.Method, request.URL.Path)
		response.WriteHeader(http.StatusNotFound)
	}
}

// refusingAddress refuses connections: nothing listens on port 1, and the system
// never hands it out, unlike the port of a listener that was just closed.
const refusingAddress = "127.0.0.1:1"

// client gets a real connection refusal while the husker is down.
func (h *tunnelledHusker) client() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			h.mu.Lock()
			if h.down {
				h.refused++
				address = refusingAddress
			}
			h.mu.Unlock()
			return new(net.Dialer).DialContext(ctx, network, address)
		},
	}}
}

type acceptedArtifact struct{}

func (acceptedArtifact) Verify(string, domain.ArtifactProvenance) error { return nil }

// The runner is out of reach for a minute, longer than the retries of a failed
// run last, and then comes back. The run has to wait it out.
func TestRunSurvivesAMinuteWithoutItsRunner(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fixture := newRunFixture(t, ctx, 3)
	husker := &tunnelledHusker{t: t, down: true}
	server := httptest.NewServer(husker)
	defer server.Close()
	huskerRunner, err := runner.NewHuskerRunner(runner.HuskerConfig{
		URL: server.URL, HTTPClient: husker.client(),
		ProvisionTimeout: 3 * time.Second, CleanupTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	workerContext, stopWorker := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		service.NewWorker(fixture.store, runner.NewVerifyingExecutor(huskerRunner, acceptedArtifact{}), "worker-1", 10*time.Millisecond).Run(workerContext)
	}()
	defer func() {
		stopWorker()
		<-stopped
	}()
	await := func(description string, done func(leaseRow) bool) leaseRow {
		t.Helper()
		for {
			row := fixture.row(t, ctx)
			if done(row) {
				return row
			}
			if row.status == domain.RunFailed {
				t.Fatalf("run failed while waiting for %s: %+v", description, row)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Each wait is skipped by moving the run's clock forward by its length.
	for outage := time.Duration(0); outage < time.Minute; {
		row := await("the run to wait", func(row leaseRow) bool {
			return row.status == domain.RunQueued && row.availableIn > time.Second
		})
		if row.attempt != 0 {
			t.Fatalf("waiting run = %+v, want no attempt spent", row)
		}
		fixture.assertWaitReason(t, ctx, domain.WaitRunnerUnreachable)
		outage += row.availableIn
		if outage >= time.Minute {
			husker.setDown(false)
		}
		if _, err := fixture.admin.Exec(ctx, `UPDATE runs SET available_at = available_at - $2::interval,
			unreachable_deadline = unreachable_deadline - $2::interval, created_at = created_at - $2::interval
			WHERE id = $1`, fixture.runID, row.availableIn); err != nil {
			t.Fatal(err)
		}
	}

	row := await("the run to finish", func(row leaseRow) bool { return row.status == domain.RunSucceeded })
	refused, automationRuns := husker.counts()
	if row.attempt != 1 || automationRuns != 1 {
		t.Fatalf("finished run = %+v with %d automation runs, want one attempt and one run", row, automationRuns)
	}
	if refused < 2 {
		t.Fatalf("refused connections = %d, want the outage to have been met", refused)
	}
	fixture.assertWaitReason(t, ctx, "")
}
