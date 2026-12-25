package database_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/runner"
	"github.com/rvben/werkt/internal/service"
)

func TestARunWhoseLogsAreNotTextIsRecorded(t *testing.T) {
	for name, test := range map[string]struct{ script, status, logs string }{
		"nul":           {`printf 'before\000after'`, domain.RunSucceeded, "before\uFFFDafter"},
		"not utf-8":     {`printf 'before\377after'`, domain.RunSucceeded, "before\uFFFDafter"},
		"cut letter":    {`head -c 1048566 /dev/zero | tr '\0' a; printf '\303\251\303\251'`, domain.RunSucceeded, "a\uFFFD\n[logs truncated]"},
		"nul in a fail": {`printf 'before\000after'; exit 3`, domain.RunFailed, "before\uFFFDafter"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			plane := newControlPlane(t, ctx)
			plane.submit(t, ctx, "dep-logs", manifestFor("logs", shellRuntime), test.script)
			if value := plane.deployed(t, ctx, "dep-logs"); value.Status != domain.DeploymentSucceeded {
				t.Fatalf("deployment = %s: %s", value.Status, value.Error)
			}
			run := plane.finished(t, ctx, plane.executor, plane.start(t, ctx, "logs", "run"))
			if run.Status != test.status || run.Attempt != 1 {
				t.Fatalf("run = %s after %d attempts: %s", run.Status, run.Attempt, run.Error)
			}
			if !strings.Contains(run.Logs, test.logs) {
				t.Fatalf("logs end with %q", run.Logs[max(0, len(run.Logs)-60):])
			}
		})
	}
}

func TestARunWhoseOutcomeIsRefusedFails(t *testing.T) {
	for name, script := range map[string]string{
		"result with nul":       `printf '{"a":"\\u0000"}' > "$WERKT_RESULT_PATH"`,
		"result with surrogate": `printf '{"a":"\\ud800"}' > "$WERKT_RESULT_PATH"`,
		"result with exponent":  `printf '{"a":1e999999}' > "$WERKT_RESULT_PATH"`,
		"notification with nul": `printf '{"notifications":[{"key":"k","title":"a\\u0000b","body":"b"}]}' > "$WERKT_CONTROL_PATH"`,
		"defer with nul":        `printf '{"defer":{"key":"k","until":"%s","data":{"a":"\\u0000"}}}' "$(date -u -v+1d +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '+1 day' +%Y-%m-%dT%H:%M:%SZ)" > "$WERKT_CONTROL_PATH"`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			plane := newControlPlane(t, ctx)
			plane.submit(t, ctx, "dep-outcome", manifestFor("outcome", shellRuntime), script)
			if value := plane.deployed(t, ctx, "dep-outcome"); value.Status != domain.DeploymentSucceeded {
				t.Fatalf("deployment = %s: %s", value.Status, value.Error)
			}
			run := plane.finished(t, ctx, plane.executor, plane.start(t, ctx, "outcome", "run"))
			if run.Status != domain.RunFailed || run.Attempt != 1 || !strings.HasPrefix(run.Error, "record run outcome: ") {
				t.Fatalf("run = %s after %d attempts: %s", run.Status, run.Attempt, run.Error)
			}
		})
	}
}

type executorFunc func(context.Context, domain.RunnableRun) (runner.Result, error)

func (f executorFunc) Execute(ctx context.Context, run domain.RunnableRun) (runner.Result, error) {
	return f(ctx, run)
}

// These say nothing about the outcome itself, so the run is repeated when its
// lease expires, even without a retry left.
func TestATemporaryErrorDoesNotFailARun(t *testing.T) {
	refuse := func(statement string) string {
		return `CREATE FUNCTION refuse_outcome() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + statement + ` RETURN NEW; END $$;
			CREATE TRIGGER refuse_outcome BEFORE UPDATE ON runs FOR EACH ROW WHEN (NEW.status = 'succeeded') EXECUTE FUNCTION refuse_outcome()`
	}
	const accept = `DROP FUNCTION IF EXISTS refuse_outcome CASCADE`
	for name, disturb := range map[string]string{
		"deadlock":        refuse(`RAISE EXCEPTION 'deadlock detected' USING ERRCODE = '40P01';`),
		"lost connection": refuse(`PERFORM pg_terminate_backend(pg_backend_pid()); PERFORM pg_sleep(1);`),
		"newer state":     `INSERT INTO automation_state (automation_id, version, value, updated_by_run_id) SELECT automation_id, 1, '{}', id FROM runs`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			plane := newControlPlane(t, ctx)
			change := func(statement string) {
				if _, err := plane.admin.Exec(context.WithoutCancel(ctx), statement); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { change(accept) })
			plane.submit(t, ctx, "dep-temporary", manifestFor("temporary", shellRuntime+"execution:\n  concurrency: forbid\n  state:\n    enabled: true\n"), "true")
			if value := plane.deployed(t, ctx, "dep-temporary"); value.Status != domain.DeploymentSucceeded {
				t.Fatalf("deployment = %s: %s", value.Status, value.Error)
			}
			id := plane.start(t, ctx, "temporary", "run")
			worker := service.NewWorker(plane.store, executorFunc(func(ctx context.Context, run domain.RunnableRun) (runner.Result, error) {
				if run.Attempt == 1 {
					change(disturb)
				} else {
					change(accept)
				}
				return plane.executor.Execute(ctx, run)
			}), "worker", 10*time.Millisecond)
			var run domain.Run
			until(t, ctx, worker.Run, func() bool {
				change(`UPDATE runs SET lease_expires_at = now() - interval '1 second' WHERE status = 'running'`)
				var err error
				if run, err = plane.store.GetRun(ctx, id); err != nil {
					t.Fatal(err)
				}
				return run.FinishedAt != nil
			})
			if run.Status != domain.RunSucceeded || run.Attempt != 2 {
				t.Fatalf("run = %s after %d attempts: %s", run.Status, run.Attempt, run.Error)
			}
		})
	}
}

func TestARunThatReusesAnApprovalKeyFails(t *testing.T) {
	ctx := testContext(t)
	plane := newControlPlane(t, ctx)
	script := `printf '{"approval":{"key":"same","title":"T","actions":[{"id":"approve","label":"Yes"}],"expiresAt":"%s"}}' "$(date -u -v+1d +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '+1 day' +%Y-%m-%dT%H:%M:%SZ)" > "$WERKT_CONTROL_PATH"`
	plane.submit(t, ctx, "dep-approval", manifestFor("approval", shellRuntime), script)
	if value := plane.deployed(t, ctx, "dep-approval"); value.Status != domain.DeploymentSucceeded {
		t.Fatalf("deployment = %s: %s", value.Status, value.Error)
	}
	if run := plane.finished(t, ctx, plane.executor, plane.start(t, ctx, "approval", "first")); run.Status != domain.RunSucceeded {
		t.Fatalf("first run = %s: %s", run.Status, run.Error)
	}
	run := plane.finished(t, ctx, plane.executor, plane.start(t, ctx, "approval", "second"))
	if run.Status != domain.RunFailed || !strings.Contains(run.Error, "approval key was already used") {
		t.Fatalf("second run = %s after %d attempts: %s", run.Status, run.Attempt, run.Error)
	}
}

func TestADeploymentWhoseDiagnosticsAreNotTextIsRecorded(t *testing.T) {
	for name, test := range map[string]struct{ manifest, status, step, text string }{
		"build succeeds":    {`  build: [sh, -c, "printf 'a\\000b'"]`, domain.DeploymentSucceeded, "build", "a\uFFFDb"},
		"build fails":       {`  build: [sh, -c, "printf 'a\\000b'; exit 3"]`, domain.DeploymentFailed, "build", "a\uFFFDb"},
		"manifest is wrong": {`  environment: {"A\0B": "x"}`, domain.DeploymentFailed, "validate", "A"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			plane := newControlPlane(t, ctx)
			plane.submit(t, ctx, "dep-text", manifestFor("text", shellRuntime+test.manifest+"\n"), "true")
			value := plane.deployed(t, ctx, "dep-text")
			if value.Status != test.status {
				t.Fatalf("deployment = %s: %s", value.Status, value.Error)
			}
			if test.status == domain.DeploymentFailed && !strings.Contains(value.Error, test.text) {
				t.Errorf("deployment error = %q", value.Error)
			}
			recorded := false
			for _, step := range value.Steps {
				recorded = recorded || step.ID == test.step && strings.Contains(step.Logs+step.Error, test.text)
			}
			if !recorded {
				t.Errorf("steps = %+v", value.Steps)
			}
		})
	}
}

func TestARunThatCannotBeReadIsFailed(t *testing.T) {
	ctx := testContext(t)
	plane := newControlPlane(t, ctx)
	plane.submit(t, ctx, "dep-unreadable", manifestFor("unreadable", shellRuntime), "true")
	if value := plane.deployed(t, ctx, "dep-unreadable"); value.Status != domain.DeploymentSucceeded {
		t.Fatalf("deployment = %s: %s", value.Status, value.Error)
	}
	id := plane.start(t, ctx, "unreadable", "run")
	if _, err := plane.admin.Exec(ctx, `UPDATE revisions SET artifact_path = '/elsewhere'`); err != nil {
		t.Fatal(err)
	}
	run := plane.finished(t, ctx, plane.executor, id)
	if run.Status != domain.RunFailed || !strings.Contains(run.Error, "/elsewhere") {
		t.Fatalf("run = %s after %d attempts: %s", run.Status, run.Attempt, run.Error)
	}
}

func TestADeploymentThatCannotBeReadIsFailed(t *testing.T) {
	ctx := testContext(t)
	plane := newControlPlane(t, ctx)
	plane.submit(t, ctx, "dep-unreadable", manifestFor("unreadable", shellRuntime), "true")
	if _, err := plane.admin.Exec(ctx, `UPDATE deployments SET source_path = '/elsewhere'`); err != nil {
		t.Fatal(err)
	}
	if value := plane.deployed(t, ctx, "dep-unreadable"); value.Status != domain.DeploymentFailed || !strings.Contains(value.Error, "/elsewhere") {
		t.Fatalf("deployment = %s: %s", value.Status, value.Error)
	}
}

type panickingExecutor struct{}

func (panickingExecutor) Execute(context.Context, domain.RunnableRun) (runner.Result, error) {
	panic("executor lost its mind")
}

func TestAPanicWhileRunningFailsThatRun(t *testing.T) {
	ctx := testContext(t)
	plane := newControlPlane(t, ctx)
	plane.submit(t, ctx, "dep-panic", manifestFor("panic", shellRuntime), "true")
	if value := plane.deployed(t, ctx, "dep-panic"); value.Status != domain.DeploymentSucceeded {
		t.Fatalf("deployment = %s: %s", value.Status, value.Error)
	}
	run := plane.finished(t, ctx, panickingExecutor{}, plane.start(t, ctx, "panic", "run"))
	if run.Status != domain.RunFailed || !strings.Contains(run.Error, "executor lost its mind") {
		t.Fatalf("run = %s after %d attempts: %s", run.Status, run.Attempt, run.Error)
	}
}

func TestAPanicWhileDeployingFailsThatDeployment(t *testing.T) {
	ctx := testContext(t)
	plane := newControlPlane(t, ctx)
	plane.submit(t, ctx, "dep-panic", manifestFor("panic", shellRuntime), "true")
	plane.deployer = service.NewDeployer(plane.store, plane.dataDir, nil, nil, func(context.Context, domain.Manifest) (domain.Manifest, error) {
		panic("deployer lost its mind")
	})
	value := plane.deployed(t, ctx, "dep-panic")
	if value.Status != domain.DeploymentFailed || !strings.Contains(value.Error, "deployer lost its mind") {
		t.Fatalf("deployment = %s: %s", value.Status, value.Error)
	}
	if len(value.Steps) != 1 || value.Steps[0].Status != domain.DeploymentStepFailed || value.Steps[0].FinishedAt == nil || value.Steps[0].Error != value.Error {
		t.Fatalf("steps = %+v", value.Steps)
	}
}

func TestACancelledDeploymentWhoseWorkerDiedIsFinished(t *testing.T) {
	for name, damage := range map[string]string{
		"readable":   `SELECT 1`,
		"unreadable": `UPDATE deployments SET source_path = '/elsewhere'`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			plane := newControlPlane(t, ctx)
			plane.submit(t, ctx, "dep-cancelled", manifestFor("cancelled", shellRuntime), "true")
			if value, err := plane.store.AcquireDeployment(ctx, "dead worker", time.Minute); err != nil || value == nil {
				t.Fatalf("acquire = %v, err = %v", value, err)
			}
			if _, err := plane.store.RequestDeploymentCancellation(ctx, "dep-cancelled", "agent:test"); err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{damage, `UPDATE deployments SET lease_expires_at = now() - interval '1 second'`} {
				if _, err := plane.admin.Exec(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			plane.deployer = service.NewDeployer(plane.store, plane.dataDir, nil, nil, func(_ context.Context, value domain.Manifest) (domain.Manifest, error) {
				t.Error("the cancelled deployment was started again")
				return value, nil
			})
			if value := plane.deployed(t, ctx, "dep-cancelled"); value.Status != domain.DeploymentCancelled {
				t.Fatalf("deployment = %s: %s", value.Status, value.Error)
			}
		})
	}
}
