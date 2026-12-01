package database

import (
	"context"
	"errors"
	"math/rand/v2"

	"github.com/jackc/pgx/v5"
)

func recordRunCapacityDenial(ctx context.Context, tx pgx.Tx, runID, workerID, logs, reason string) (string, int, error) {
	// Spread out workers retrying against the same host's memory reserve.
	delaySeconds := 120 + rand.IntN(31)
	var status string
	var attempts int
	err := tx.QueryRow(ctx, `
		WITH claim AS (
			SELECT id, COALESCE(capacity_deadline, now() + interval '30 minutes') AS deadline
			FROM runs WHERE id = $1 AND status = 'running' AND lease_owner = $2
			FOR UPDATE
		)
		UPDATE runs r SET
			status = CASE WHEN now() < claim.deadline THEN 'queued' ELSE 'failed' END,
			attempt = r.attempt - 1,
			started_at = CASE WHEN r.attempt > 1 THEN r.started_at END,
			logs = $3,
			error = CASE WHEN now() < claim.deadline THEN $4 ELSE 'capacity wait expired: ' || $4 END,
			capacity_deadline = claim.deadline,
			available_at = LEAST(now() + $5::integer * interval '1 second', GREATEST(now(), claim.deadline)),
			finished_at = CASE WHEN now() >= claim.deadline THEN now() END,
			lease_owner = NULL, lease_expires_at = NULL,
			replay_state = NULL, replay_state_version = NULL
		FROM claim WHERE r.id = claim.id
		RETURNING r.status, r.attempt`, runID, workerID, logs, reason, delaySeconds).Scan(&status, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, ErrRunLeaseLost
	}
	return status, attempts, err
}
