package database

import (
	"context"
	"errors"
	"math/rand/v2"

	"github.com/jackc/pgx/v5"
	"github.com/rvben/werkt/internal/domain"
)

// runnerWait describes how a run waits in the queue for a runner that could
// not take it. Its automation has not started, so waiting spends no attempt.
type runnerWait struct {
	reason string
	// The delay before the next check, spread so that waiting runs do not all
	// reach the runner at the same moment.
	delaySeconds  int
	jitterSeconds int
	expired       string
}

func runnerWaitFor(err error) (runnerWait, bool) {
	switch {
	case errors.Is(err, domain.ErrRunnerCapacity):
		return runnerWait{
			reason: domain.WaitRunnerCapacity, delaySeconds: 120, jitterSeconds: 30,
			expired: "capacity wait expired: ",
		}, true
	case errors.Is(err, domain.ErrRunnerUnreachable):
		return runnerWait{
			reason: domain.WaitRunnerUnreachable, delaySeconds: 15, jitterSeconds: 15,
			expired: "runner wait expired: ",
		}, true
	default:
		return runnerWait{}, false
	}
}

// waitForRunner puts a claimed run back in the queue, or fails it when its wait
// is over. An attempt may wait 30 minutes for capacity and 30 minutes for a
// runner that cannot be reached, each counted from the first time it had to. A
// claim that does not follow a wait clears the second. A scheduled run stops waiting
// for an unreachable runner sooner when its schedule has queued another run
// since, so a long outage does not leave a backlog. It returns the resulting
// status and the number of attempts spent.
func waitForRunner(ctx context.Context, tx pgx.Tx, runID, workerID, logs, message string, wait runnerWait) (string, int, error) {
	delay := wait.delaySeconds + rand.IntN(wait.jitterSeconds+1)
	var status string
	var attempts int
	err := tx.QueryRow(ctx, `
		WITH claim AS (
			SELECT r.id, r.automation_id, r.event_id, reason.unreachable, COALESCE(
				CASE WHEN reason.unreachable THEN r.unreachable_deadline ELSE r.capacity_deadline END,
				now() + interval '30 minutes') AS deadline
			FROM runs r, (SELECT $6::text = 'runner_unreachable' AS unreachable) reason
			WHERE r.id = $1 AND r.status = 'running' AND r.lease_owner = $2
			FOR UPDATE OF r
		), verdict AS (
			SELECT claim.*, now() >= claim.deadline AS expired, claim.unreachable AND EXISTS (
				SELECT 1 FROM runs later
				JOIN events later_event ON later_event.id = later.event_id
				JOIN events event ON event.id = claim.event_id AND event.trigger_key = later_event.trigger_key
				WHERE later.automation_id = claim.automation_id
					AND later.created_at > claim.deadline - interval '30 minutes'
					AND event.envelope->'trigger'->>'type' = 'schedule'
					AND later_event.envelope->'trigger'->>'type' = 'schedule'
			) AS replaced
			FROM claim
		)
		UPDATE runs r SET
			status = CASE WHEN verdict.expired OR verdict.replaced THEN 'failed' ELSE 'queued' END,
			wait_reason = $6,
			attempt = r.attempt - 1,
			started_at = CASE WHEN r.attempt > 1 THEN r.started_at END,
			logs = $3,
			error = CASE WHEN verdict.expired THEN $7
				WHEN verdict.replaced THEN 'replaced by the next run of its schedule: ' ELSE '' END || $4,
			capacity_deadline = CASE WHEN verdict.unreachable THEN r.capacity_deadline ELSE verdict.deadline END,
			unreachable_deadline = CASE WHEN verdict.unreachable THEN verdict.deadline ELSE r.unreachable_deadline END,
			available_at = LEAST(now() + $5::integer * interval '1 second', GREATEST(now(), verdict.deadline)),
			finished_at = CASE WHEN verdict.expired OR verdict.replaced THEN now() END,
			lease_owner = NULL, lease_expires_at = NULL,
			replay_state = NULL, replay_state_version = NULL
		FROM verdict WHERE r.id = verdict.id
		RETURNING r.status, r.attempt`,
		runID, workerID, logs, message, delay, wait.reason, wait.expired).Scan(&status, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, ErrRunLeaseLost
	}
	return status, attempts, err
}
