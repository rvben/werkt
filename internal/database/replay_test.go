package database

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/provenance"
)

func TestLoadReplayRunUsesFinalAttemptSnapshotIntegration(t *testing.T) {
	url := os.Getenv("WERKT_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("WERKT_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	store, err := Open(ctx, url, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `TRUNCATE automations CASCADE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := store.pool.Exec(context.Background(), `TRUNCATE automations CASCADE`); err != nil {
			t.Error(err)
		}
	})

	manifest := domain.Manifest{
		Metadata: domain.Metadata{Name: ReplayAutomationID, Project: "integration"},
		Runtime:  domain.Runtime{Image: "python@sha256:" + strings.Repeat("a", 64), Command: []string{"python3", "main.py"}},
		Execution: domain.Execution{
			Concurrency: "forbid", Retries: 1, State: domain.StatePolicy{Enabled: true},
		},
	}
	attestor, err := provenance.NewAttestor(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	deploy := func(value domain.Manifest, contentHash string) {
		t.Helper()
		artifact := testStorageFixture(t, dir, "artifacts", contentHash)
		attestation, err := attestor.Attest(artifact, value, contentHash)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Deploy(ctx, value, contentHash, artifact, attestation); err != nil {
			t.Fatal(err)
		}
	}
	deploy(manifest, strings.Repeat("1", 64))
	id, created, err := store.EnqueueManualRun(ctx, ReplayAutomationID, "state-replay", "", json.RawMessage(`{"fixture":true}`), "test")
	if err != nil || !created {
		t.Fatalf("enqueue id=%q created=%v error=%v", id, created, err)
	}
	requireReplayError := func(runID string, expected error) {
		t.Helper()
		if _, err := store.LoadReplayRun(ctx, runID); !errors.Is(err, expected) {
			t.Fatalf("replay error=%v, expected=%v", err, expected)
		}
	}
	requireReplayError("missing-run", ErrRunNotFound)
	requireReplayError(id, ErrRunNotReplayable)

	claim := func(version int64, want string) *domain.RunnableRun {
		t.Helper()
		run, err := store.AcquireRun(ctx, "replay-worker", time.Minute)
		if err != nil || run == nil || run.StateVersion != version || string(run.State) != want {
			t.Fatalf("claim=%#v error=%v, expected state %s at version %d", run, err, want, version)
		}
		return run
	}
	initial := claim(0, "{}")
	revision := initial.RevisionID
	if err := store.FailRun(ctx, initial.Run, "replay-worker", "first failure", errors.New("first error")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO automation_state (automation_id, version, value) VALUES ($1, 7, '{"value": "original"}')`, ReplayAutomationID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE runs SET available_at = now() WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	final := claim(7, `{"value": "original"}`)
	if err := store.FailRun(ctx, final.Run, "replay-worker", "second failure", errors.New("second error")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE automation_state SET version = 8, value = '{"value": "current"}' WHERE automation_id = $1`, ReplayAutomationID); err != nil {
		t.Fatal(err)
	}
	nextManifest := manifest
	nextManifest.Runtime.Image = "python@sha256:" + strings.Repeat("b", 64)
	deploy(nextManifest, strings.Repeat("2", 64))

	replay, err := store.LoadReplayRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Attempt != 2 || replay.RevisionID != revision || replay.ArtifactPath != initial.ArtifactPath ||
		replay.Manifest.Runtime.Image != manifest.Runtime.Image || replay.Provenance != initial.Provenance ||
		replay.StateVersion != 7 || string(replay.State) != string(final.State) || replay.Event.ID != final.Event.ID ||
		string(replay.Event.Data) != string(final.Event.Data) || replay.Logs != "second failure" || replay.Error != "second error" {
		t.Fatalf("unexpected replay inputs: %#v", replay)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE runs SET replay_state = NULL, replay_state_version = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	requireReplayError(id, ErrRunNotReplayable)
}
