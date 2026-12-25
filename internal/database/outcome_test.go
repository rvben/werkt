package database_test

import (
	"strings"
	"testing"

	"github.com/rvben/werkt/internal/domain"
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
