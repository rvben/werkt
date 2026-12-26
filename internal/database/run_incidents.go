package database

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/rvben/werkt/internal/domain"
)

func runFailureReason(err error) string {
	switch {
	case errors.Is(err, domain.ErrRunnerUnreachable):
		return domain.WaitRunnerUnreachable
	case errors.Is(err, domain.ErrUpstreamAuthentication):
		return "upstream_authentication"
	case errors.Is(err, domain.ErrUpstreamUnavailable):
		return "upstream_unavailable"
	case errors.Is(err, domain.ErrRunTimeout):
		return "run_timeout"
	default:
		return "run_failed"
	}
}

func recordRunFailure(ctx context.Context, tx pgx.Tx, run domain.Run, reason string) (bool, error) {
	var count int
	err := tx.QueryRow(ctx, `
		INSERT INTO run_failure_incidents (automation_id, trigger_key, reason, last_failed_at)
		SELECT $1, trigger_key, $2, clock_timestamp() FROM events WHERE id = $3
		ON CONFLICT (automation_id, trigger_key, reason) DO UPDATE
		SET failure_count = run_failure_incidents.failure_count + 1,
			successful_runs = 0,
			last_failed_at = GREATEST(run_failure_incidents.last_failed_at, EXCLUDED.last_failed_at)
		RETURNING failure_count`, run.AutomationID, reason, run.EventID).Scan(&count)
	return count == 1, err
}

func recoverRunFailures(ctx context.Context, tx pgx.Tx, run domain.Run) error {
	// A run already in flight when the latest failure finished cannot show
	// recovery. A second clean run avoids paging on every intermittent stall.
	_, err := tx.Exec(ctx, `
		UPDATE run_failure_incidents i
		SET successful_runs = successful_runs + 1
		FROM events e, runs r
		WHERE e.id = $2 AND r.id = $3 AND i.automation_id = $1
			AND i.trigger_key = e.trigger_key AND r.started_at > i.last_failed_at`,
		run.AutomationID, run.EventID, run.ID)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		DELETE FROM run_failure_incidents i USING events e
		WHERE e.id = $2 AND i.automation_id = $1 AND i.trigger_key = e.trigger_key
			AND i.successful_runs >= 2
		RETURNING i.reason, i.failure_count`, run.AutomationID, run.EventID)
	if err != nil {
		return err
	}
	type incident struct {
		Reason string
		Count  int
	}
	resolved, err := pgx.CollectRows(rows, pgx.RowToStructByPos[incident])
	if err != nil {
		return err
	}
	for _, i := range resolved {
		if err := enqueueRecovery(ctx, tx, run, i.Reason, i.Count); err != nil {
			return err
		}
	}
	return nil
}

func enqueueRecovery(ctx context.Context, tx pgx.Tx, run domain.Run, reason string, count int) error {
	return enqueueNotificationEvent(ctx, tx, "run.recovered", run.AutomationID, run.ID+":"+reason,
		map[string]any{"runId": run.ID, "reason": reason, "failureCount": count})
}
