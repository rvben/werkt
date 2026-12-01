package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/rvben/werkt/internal/domain"
)

const ReplayAutomationID = "state-limit-smoke"

var ErrRunNotReplayable = errors.New("run cannot be replayed")

// LoadReplayRun reads the failed attempt's pinned revision, event and state snapshot.
func (s *Store) LoadReplayRun(ctx context.Context, id string) (domain.RunnableRun, error) {
	var run domain.RunnableRun
	var manifest, provenance, event []byte
	var stateVersion *int64
	err := s.pool.QueryRow(ctx, `
		SELECT r.id, r.automation_id, r.revision_id, r.event_id, r.status, r.attempt, r.error, r.logs,
			rev.artifact_path, rev.manifest, rev.provenance, e.envelope,
			r.replay_state, r.replay_state_version
		FROM runs r
		JOIN revisions rev ON rev.id = r.revision_id
		JOIN events e ON e.id = r.event_id
		WHERE r.id = $1`, id).Scan(
		&run.ID, &run.AutomationID, &run.RevisionID, &run.EventID, &run.Status, &run.Attempt,
		&run.Error, &run.Logs, &run.ArtifactPath, &manifest, &provenance, &event, &run.State, &stateVersion,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.RunnableRun{}, ErrRunNotFound
	}
	if err != nil {
		return domain.RunnableRun{}, err
	}
	if run.AutomationID != ReplayAutomationID || run.Status != domain.RunFailed {
		return domain.RunnableRun{}, fmt.Errorf("%w: expected a failed %s run", ErrRunNotReplayable, ReplayAutomationID)
	}
	if run.ArtifactPath == "" {
		return domain.RunnableRun{}, ErrRevisionArtifactUnavailable
	}
	if run.State == nil || stateVersion == nil {
		return domain.RunnableRun{}, fmt.Errorf("%w: original attempt state was not recorded", ErrRunNotReplayable)
	}
	run.StateVersion = *stateVersion
	if err := json.Unmarshal(manifest, &run.Manifest); err != nil {
		return domain.RunnableRun{}, err
	}
	if err := json.Unmarshal(provenance, &run.Provenance); err != nil {
		return domain.RunnableRun{}, err
	}
	runtime := run.Manifest.Runtime
	if run.Manifest.Metadata.Name != ReplayAutomationID || run.Provenance.AutomationID != ReplayAutomationID ||
		!run.Manifest.Execution.State.Enabled || runtime.Image == "" || runtime.Image != run.Provenance.RuntimeImage ||
		len(runtime.Egress) > 0 || len(runtime.Secrets) > 0 || len(runtime.Tools) > 0 || runtime.ResolvedTools != nil {
		return domain.RunnableRun{}, fmt.Errorf("%w: revision must have signed offline stateful execution inputs", ErrRunNotReplayable)
	}
	if err := json.Unmarshal(event, &run.Event); err != nil {
		return domain.RunnableRun{}, err
	}
	run.ArtifactPath, err = s.resolveStorageLocation(run.ArtifactPath)
	return run, err
}
