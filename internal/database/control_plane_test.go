package database_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rvben/werkt/internal/database"
	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/provenance"
	"github.com/rvben/werkt/internal/runner"
	"github.com/rvben/werkt/internal/service"
)

// controlPlane is the part of `werkt serve` that turns a package into finished
// runs: the deployment worker with the process builder, and run workers behind
// artifact verification.
type controlPlane struct {
	store    *database.Store
	admin    *pgxpool.Pool
	dataDir  string
	deployer *service.Deployer
	executor runner.Executor
}

func newControlPlane(t *testing.T, ctx context.Context) controlPlane {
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
		if _, err := admin.Exec(context.Background(), `TRUNCATE deployments, approvals, automation_state, notification_deliveries, notification_events, audit_events, runs, events, triggers, revisions, automations CASCADE`); err != nil {
			t.Errorf("reset database: %v", err)
		}
	}
	reset()
	t.Cleanup(reset)
	attestor, err := provenance.NewAttestor(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	process := runner.NewProcessRunnerWithStateLimit(0)
	return controlPlane{
		store: store, admin: admin, dataDir: dataDir,
		deployer: service.NewDeployer(store, dataDir, process, attestor, nil),
		executor: runner.NewVerifyingExecutor(process, attestor),
	}
}

// manifestFor returns a package manifest that runs main.sh. extra is appended
// to it, at the top level.
func manifestFor(name, extra string) string {
	return fmt.Sprintf(`apiVersion: werkt.dev/v1
kind: Automation
metadata:
  name: %s
  project: tests
triggers:
  - id: timer
    type: schedule
    config:
      cron: "0 4 1 1 *"
%s`, name, extra)
}

const shellRuntime = `runtime:
  language: shell
  command: [sh, main.sh]
`

func (c controlPlane) submit(t *testing.T, ctx context.Context, id, manifest, script string) {
	t.Helper()
	source := filepath.Join(c.dataDir, "deployment-sources", id)
	if err := os.MkdirAll(source, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"automation.yaml": manifest, "main.sh": script} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if _, created, err := c.store.CreateDeployment(ctx, id, id, strings.Repeat("f", 64), "sha256:"+strings.Repeat("e", 64), source, "agent:test"); err != nil || !created {
		t.Fatalf("create deployment created=%v err=%v", created, err)
	}
}

// until runs loop, one of the server's background loops, until done reports
// true. It fails the test when that takes longer than a loop ever needs.
func until(t *testing.T, ctx context.Context, loop func(context.Context), done func() bool) {
	t.Helper()
	loopContext, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { defer close(stopped); loop(loopContext) }()
	defer func() { stop(); <-stopped }()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not reach the expected state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c controlPlane) deployed(t *testing.T, ctx context.Context, id string) domain.Deployment {
	t.Helper()
	var value domain.Deployment
	worker := service.NewDeploymentWorker(c.store, c.deployer, "deployments", 10*time.Millisecond)
	until(t, ctx, worker.Run, func() bool {
		var err error
		if value, err = c.store.GetDeployment(ctx, id); err != nil {
			t.Fatal(err)
		}
		return value.FinishedAt != nil
	})
	return value
}

func (c controlPlane) start(t *testing.T, ctx context.Context, name, key string) string {
	t.Helper()
	var revision string
	if err := c.admin.QueryRow(ctx, `SELECT active_revision_id FROM automations WHERE id = $1`, name).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	id, created, err := c.store.EnqueueManualRun(ctx, name, key, revision, json.RawMessage(`{}`), "agent:test")
	if err != nil || !created {
		t.Fatalf("enqueue created=%v err=%v", created, err)
	}
	return id
}

func (c controlPlane) finished(t *testing.T, ctx context.Context, executor runner.Executor, id string) domain.Run {
	t.Helper()
	var value domain.Run
	worker := service.NewWorker(c.store, executor, "worker", 10*time.Millisecond)
	until(t, ctx, worker.Run, func() bool {
		var err error
		if value, err = c.store.GetRun(ctx, id); err != nil {
			t.Fatal(err)
		}
		return value.FinishedAt != nil
	})
	return value
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}
