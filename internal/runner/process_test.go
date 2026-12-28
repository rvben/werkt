package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/domain"
	"github.com/rvben/werkt/internal/provenance"
	"github.com/rvben/werkt/internal/runner"
	pythonsdk "github.com/rvben/werkt/sdk/python"
)

type staticSecrets map[string]string

func (s staticSecrets) Resolve(_ context.Context, names []string) (map[string]string, error) {
	values := make(map[string]string, len(names))
	for _, name := range names {
		value, ok := s[name]
		if !ok {
			return nil, errors.New("secret not found")
		}
		values[name] = value
	}
	return values, nil
}

func TestProcessRunnerUsesLanguageNeutralContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	t.Setenv("WERKT_MANAGEMENT_TOKEN", "must-not-be-inherited")
	script := []byte("#!/bin/sh\nset -eu\ntest \"$SERVICE_TOKEN\" = runtime-secret-value\ntest -z \"${WERKT_MANAGEMENT_TOKEN+x}\"\necho \"running $SERVICE_TOKEN\"\nprintf '{\"ok\":true}' > \"$WERKT_RESULT_PATH\"\n")
	path := filepath.Join(directory, "run.sh")
	if err := os.WriteFile(path, script, 0o700); err != nil {
		t.Fatal(err)
	}
	eventData := json.RawMessage(`{"message":"hello"}`)
	value := domain.RunnableRun{
		Run:          domain.Run{ID: "run_test", AutomationID: "example", RevisionID: "rev_test"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime: domain.Runtime{
				Language: "shell",
				Command:  []string{"./run.sh"},
				Secrets:  map[string]string{"SERVICE_TOKEN": "ops/runtime-token"},
			},
			Execution: domain.Execution{Timeout: "5s"},
		},
		Event: domain.EventEnvelope{ID: "evt_test", Data: eventData},
	}

	result, err := runner.NewProcessRunner(staticSecrets{"ops/runtime-token": "runtime-secret-value"}).Execute(context.Background(), value)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if string(result.Output) != `{"ok":true}` {
		t.Fatalf("output = %s", result.Output)
	}
	if result.Logs != "[stdout]\nrunning [REDACTED]\n" {
		t.Fatalf("logs = %q", result.Logs)
	}
}

func TestProcessRunnerProvidesAndReturnsTransactionalState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	script := []byte("#!/bin/sh\nset -eu\ntest \"$WERKT_STATE_VERSION\" = 4\ntest -n \"$WERKT_STATE_PATH\"\ntest \"$(cat \"$WERKT_STATE_PATH\")\" = '{\"count\":1}'\nprintf '{\"count\":2}' > \"$WERKT_STATE_PATH\"\nprintf '{\"ok\":true}' > \"$WERKT_RESULT_PATH\"\n")
	if err := os.WriteFile(filepath.Join(directory, "run.sh"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	value := domain.RunnableRun{
		Run:          domain.Run{ID: "run_state", AutomationID: "stateful", RevisionID: "rev_state"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Language: "shell", Command: []string{"./run.sh"}},
			Execution: domain.Execution{Timeout: "5s", Concurrency: "forbid", State: domain.StatePolicy{Enabled: true}},
		},
		State:        json.RawMessage(`{"count":1}`),
		StateVersion: 4,
	}
	result, err := runner.NewProcessRunner().Execute(context.Background(), value)
	if err != nil {
		t.Fatal(err)
	}
	if string(result.State) != `{"count":2}` {
		t.Fatalf("state = %s", result.State)
	}
}

func TestProcessRunnerReturnsValidatedDeferredContinuation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	script := []byte("#!/bin/sh\nset -eu\ntest -n \"$WERKT_CONTROL_PATH\"\nprintf '%s' '{\"defer\":{\"key\":\"recording-42.poll\",\"until\":\"" + until + "\",\"data\":{\"jobId\":\"42\"}}}' > \"$WERKT_CONTROL_PATH\"\n")
	if err := os.WriteFile(filepath.Join(directory, "run.sh"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	value := domain.RunnableRun{
		Run:          domain.Run{ID: "run_defer", AutomationID: "stateful", RevisionID: "rev_state"},
		ArtifactPath: directory,
		Manifest:     domain.Manifest{Runtime: domain.Runtime{Language: "shell", Command: []string{"./run.sh"}}, Execution: domain.Execution{Timeout: "5s"}},
	}
	result, err := runner.NewProcessRunner().Execute(context.Background(), value)
	if err != nil {
		t.Fatal(err)
	}
	if result.Control.Defer == nil || result.Control.Defer.Key != "recording-42.poll" || string(result.Control.Defer.Data) != `{"jobId":"42"}` {
		t.Fatalf("control = %#v", result.Control)
	}
}

func TestProcessRunnerAcceptsApprovalWithExpiryContinuation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	script := []byte("#!/bin/sh\nset -eu\nprintf '%s' '{\"defer\":{\"key\":\"next\",\"until\":\"" + until + "\"},\"approval\":{\"key\":\"review\",\"title\":\"Review\",\"expiresAt\":\"" + until + "\",\"actions\":[{\"id\":\"approve\",\"label\":\"Approve\"}]}}' > \"$WERKT_CONTROL_PATH\"\n")
	if err := os.WriteFile(filepath.Join(directory, "run.sh"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	value := domain.RunnableRun{Run: domain.Run{ID: "run_bad_control"}, ArtifactPath: directory, Manifest: domain.Manifest{Runtime: domain.Runtime{Command: []string{"./run.sh"}}, Execution: domain.Execution{Timeout: "5s"}}}
	result, err := runner.NewProcessRunner().Execute(context.Background(), value)
	if err != nil {
		t.Fatal(err)
	}
	if result.Control.Defer == nil || result.Control.Approval == nil {
		t.Fatalf("control = %#v", result.Control)
	}
}

func TestProcessRunnerRejectsInvalidTransactionalState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	script := []byte("#!/bin/sh\nset -eu\nprintf '[]' > \"$WERKT_STATE_PATH\"\n")
	if err := os.WriteFile(filepath.Join(directory, "run.sh"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	value := domain.RunnableRun{
		Run:          domain.Run{ID: "run_bad_state", AutomationID: "stateful", RevisionID: "rev_state"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Language: "shell", Command: []string{"./run.sh"}},
			Execution: domain.Execution{Timeout: "5s", Concurrency: "forbid", State: domain.StatePolicy{Enabled: true}},
		},
		State: json.RawMessage(`{}`),
	}
	_, err := runner.NewProcessRunner().Execute(context.Background(), value)
	if err == nil || !strings.Contains(err.Error(), "JSON object") {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestProcessRunnerRejectsManifestEgressInsteadOfIgnoringIt(t *testing.T) {
	runtime := domain.Runtime{
		Command: []string{"true"},
		Egress:  []domain.EgressRule{{Host: "api.example.com", Port: 443}},
	}
	runner := runner.NewProcessRunner()

	buildErr := runner.Build(context.Background(), t.TempDir(), domain.Manifest{Runtime: runtime}, nil)
	if buildErr == nil || !strings.Contains(buildErr.Error(), "cannot enforce network policy") {
		t.Fatalf("Build() error = %v", buildErr)
	}

	_, executeErr := runner.Execute(context.Background(), domain.RunnableRun{Manifest: domain.Manifest{Runtime: runtime}})
	if executeErr == nil || !strings.Contains(executeErr.Error(), "cannot enforce network policy") {
		t.Fatalf("Execute() error = %v", executeErr)
	}
}

func TestProcessRunnerBuildsWithManifestEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	t.Setenv("WERKT_SECRET_KEY", "must-not-reach-build")
	value := domain.Manifest{Runtime: domain.Runtime{
		Build:       []string{"/bin/sh", "-c", `test -z "${WERKT_SECRET_KEY+x}"; printf '%s' "$BUILD_VALUE" > built`},
		Environment: map[string]string{"BUILD_VALUE": "from-manifest"},
	}}
	if err := runner.NewProcessRunner().Build(context.Background(), directory, value, nil); err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(directory, "built"))
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != "from-manifest" {
		t.Fatalf("built contents = %q", contents)
	}
}

func TestProcessRunnerRunsPromotionChecksInOrderAndReportsDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	value := domain.Manifest{
		Runtime: domain.Runtime{
			Language:    "python",
			Build:       []string{"/bin/sh", "-c", `printf build >> order; echo built`},
			Environment: map[string]string{"CHECK_VALUE": "expected", "PYTHONPATH": "unsafe-override"},
		},
		Deployment: domain.DeploymentPolicy{Checks: []domain.DeploymentCheck{
			{ID: "unit", Command: []string{"/bin/sh", "-c", `test "$CHECK_VALUE" = expected; test "$PYTHONPATH" = .werkt-sdk/python; printf unit >> order; echo checked`}},
		}},
	}
	var updates []domain.DeploymentStepUpdate
	err := runner.NewProcessRunner().Build(context.Background(), directory, value, func(update domain.DeploymentStepUpdate) error {
		updates = append(updates, update)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	order, err := os.ReadFile(filepath.Join(directory, "order"))
	if err != nil {
		t.Fatal(err)
	}
	if string(order) != "buildunit" {
		t.Fatalf("promotion order=%q", order)
	}
	if len(updates) != 4 || updates[0].ID != "build" || updates[1].Logs != "built\n" || updates[2].ID != "check:unit" || updates[3].Status != domain.DeploymentStepSucceeded {
		t.Fatalf("updates=%#v", updates)
	}
}

func TestProcessRunnerStopsAfterFailedPromotionCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	value := domain.Manifest{
		Deployment: domain.DeploymentPolicy{Checks: []domain.DeploymentCheck{
			{ID: "unit", Command: []string{"/bin/sh", "-c", `echo failure-output; exit 7`}},
			{ID: "later", Command: []string{"/bin/sh", "-c", `touch should-not-run`}},
		}},
	}
	var updates []domain.DeploymentStepUpdate
	err := runner.NewProcessRunner().Build(context.Background(), directory, value, func(update domain.DeploymentStepUpdate) error {
		updates = append(updates, update)
		return nil
	})
	if err == nil {
		t.Fatal("Build() error = nil")
	}
	if len(updates) != 2 || updates[1].Status != domain.DeploymentStepFailed || updates[1].Logs != "failure-output\n" {
		t.Fatalf("updates=%#v", updates)
	}
	if _, err := os.Stat(filepath.Join(directory, "should-not-run")); !os.IsNotExist(err) {
		t.Fatalf("later check ran: %v", err)
	}
}

// The worker releases an attempt back to the queue, rather than failing it,
// only when the attempt's error reports the shutdown's cancellation.
func TestProcessRunnerReportsCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	script := []byte("#!/bin/sh\ntouch \"$0.started\"\nexec sleep 30\n")
	path := filepath.Join(directory, "run.sh")
	if err := os.WriteFile(path, script, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(path + ".started"); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	_, err := runner.NewProcessRunner(staticSecrets{}).Execute(ctx, domain.RunnableRun{
		Run:          domain.Run{ID: "run_cancelled", AutomationID: "example", RevisionID: "rev_test"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Language: "shell", Command: []string{"./run.sh"}},
			Execution: domain.Execution{Timeout: "30s"},
		},
	})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("Execute() error = %v, want one reporting context.Canceled and no timeout", err)
	}
}

// A cancelled attempt is released for immediate pickup, so nothing it started
// may outlive it: a leftover child would overlap the next attempt, and while it
// holds the output pipe open the cancelled attempt cannot even return.
func TestProcessRunnerStopsDescendantsOfACancelledAttempt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	script := []byte("#!/bin/sh\nsleep 30 &\necho $! > \"$0.child\"\nwait\n")
	path := filepath.Join(directory, "run.sh")
	if err := os.WriteFile(path, script, 0o700); err != nil {
		t.Fatal(err)
	}
	childPID := path + ".child"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if data, err := os.ReadFile(childPID); err == nil && strings.TrimSpace(string(data)) != "" {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	started := time.Now()
	_, err := runner.NewProcessRunner(staticSecrets{}).Execute(ctx, domain.RunnableRun{
		Run:          domain.Run{ID: "run_descendants", AutomationID: "example", RevisionID: "rev_test"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Language: "shell", Command: []string{"./run.sh"}},
			Execution: domain.Execution{Timeout: "60s"},
		},
	})
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("cancelled attempt returned after %s, want promptly", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute() error = %v, want one reporting context.Canceled", err)
	}
	data, readErr := os.ReadFile(childPID)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if convErr != nil {
		t.Fatal(convErr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d of the cancelled attempt is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestProcessRunnerClassifiesDependencyExitCodesOnlyWhenEnabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	for _, tc := range []struct {
		status  string
		enabled bool
		want    error
	}{
		{"75", true, domain.ErrUpstreamUnavailable},
		{"77", true, domain.ErrUpstreamAuthentication},
		{"77", false, nil},
	} {
		_, err := runner.NewProcessRunner().Execute(context.Background(), domain.RunnableRun{
			Run:          domain.Run{ID: "run_exit", AutomationID: "example", RevisionID: "rev_test"},
			ArtifactPath: t.TempDir(),
			Manifest: domain.Manifest{
				Runtime:   domain.Runtime{Language: "shell", Command: []string{"sh", "-c", "exit " + tc.status}},
				Execution: domain.Execution{DependencyExitCodes: tc.enabled},
			},
		})
		if err == nil || !strings.Contains(err.Error(), tc.status) ||
			errors.Is(err, domain.ErrUpstreamUnavailable) != (tc.want == domain.ErrUpstreamUnavailable) ||
			errors.Is(err, domain.ErrUpstreamAuthentication) != (tc.want == domain.ErrUpstreamAuthentication) {
			t.Fatalf("exit %s with dependency exit codes enabled=%v: error = %v, want reason %v", tc.status, tc.enabled, err, tc.want)
		}
	}
}

func TestProcessRunnerReportsItsOwnTimeoutAsATimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "run.sh"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := runner.NewProcessRunner(staticSecrets{}).Execute(context.Background(), domain.RunnableRun{
		Run:          domain.Run{ID: "run_timeout", AutomationID: "example", RevisionID: "rev_test"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Language: "shell", Command: []string{"./run.sh"}},
			Execution: domain.Execution{Timeout: "1s"},
		},
	})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "exceeded timeout 1s") {
		t.Fatalf("Execute() error = %v, want the attempt's own timeout", err)
	}
}

func TestProcessRunnerDoesNotBlameTheAutomationForItsCallersDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is POSIX-specific")
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "run.sh"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := runner.NewProcessRunner(staticSecrets{}).Execute(parent, domain.RunnableRun{
		Run:          domain.Run{ID: "run_parent_deadline", AutomationID: "example", RevisionID: "rev_test"},
		ArtifactPath: directory,
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Language: "shell", Command: []string{"./run.sh"}},
			Execution: domain.Execution{Timeout: "10m"},
		},
	})
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout 10m") || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("Execute() error = %v, want an interruption by the caller, not the automation's own timeout", err)
	}
}

func TestProcessRunnerPreservesPythonArtifact(t *testing.T) {
	directory := t.TempDir()
	if err := pythonsdk.Install(directory); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"main.py": "import plan\nfrom werkt.steps import Step\nassert Step(plan.name).name == 'demo'\n",
		"plan.py": "name = 'demo'\n",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := domain.RunnableRun{
		Run:          domain.Run{ID: "run_test", AutomationID: "example", RevisionID: "rev_test"},
		ArtifactPath: directory,
		Manifest:     domain.Manifest{Runtime: domain.Runtime{Language: "python", Command: []string{"python3", "main.py"}}, Execution: domain.Execution{Timeout: "10s"}},
	}
	before, err := provenance.DigestDirectory(directory)
	if err != nil {
		t.Fatal(err)
	}
	worker := runner.NewProcessRunner()
	for i := 1; i <= 2; i++ {
		if result, err := worker.Execute(t.Context(), run); err != nil {
			t.Fatalf("run %d: %v %s", i, err, result.Logs)
		}
		after, err := provenance.DigestDirectory(directory)
		if err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("Python imports changed signed artifact after run %d", i)
		}
	}
}
