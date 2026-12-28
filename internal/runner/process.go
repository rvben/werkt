package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/rvben/werkt/internal/domain"
)

const maxLogs = 1 << 20

// processWaitDelay bounds how long a cancelled command's output is still read
// after its process group has been killed.
const processWaitDelay = 5 * time.Second

// commandInGroup starts argv in a process group of its own and, when ctx ends,
// kills the whole group rather than only the command. Anything the command
// started would otherwise outlive a cancelled attempt, overlap the attempt that
// replaces it, and hold the output pipes open so the cancellation never returns.
func commandInGroup(ctx context.Context, argv []string) *exec.Cmd {
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	command.WaitDelay = processWaitDelay
	return command
}

type ProcessRunner struct {
	secrets       SecretResolver
	maxStateBytes int
}

func NewProcessRunner(resolvers ...SecretResolver) *ProcessRunner {
	return NewProcessRunnerWithStateLimit(0, resolvers...)
}

func NewProcessRunnerWithStateLimit(maxBytes int, resolvers ...SecretResolver) *ProcessRunner {
	var resolver SecretResolver
	if len(resolvers) > 0 {
		resolver = resolvers[0]
	}
	return &ProcessRunner{secrets: resolver, maxStateBytes: automationStateLimit(maxBytes)}
}

func (r *ProcessRunner) Build(ctx context.Context, directory string, value domain.Manifest, reporter domain.DeploymentStepReporter) error {
	if len(value.Runtime.Egress) > 0 {
		return errors.New("runtime.egress requires the husker executor; the process executor cannot enforce network policy")
	}
	if len(value.Runtime.Build) > 0 {
		if err := runPromotionCommand(ctx, directory, promotionEnvironment(value.Runtime), "build", "build", value.Runtime.Build, reporter); err != nil {
			return fmt.Errorf("build automation: %w", err)
		}
	}
	for _, check := range value.Deployment.Checks {
		checkContext, cancel := context.WithTimeout(ctx, check.TimeoutDuration())
		err := runPromotionCommand(checkContext, directory, promotionEnvironment(value.Runtime), "check:"+check.ID, "check", check.Command, reporter)
		cancel()
		if err != nil {
			if errors.Is(checkContext.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("check %s exceeded timeout %s: %w", check.ID, check.TimeoutDuration(), checkContext.Err())
			}
			return fmt.Errorf("check %s: %w", check.ID, err)
		}
	}
	return nil
}

func runPromotionCommand(ctx context.Context, directory string, values map[string]string, id, kind string, argv []string, reporter domain.DeploymentStepReporter) error {
	if reporter != nil {
		if err := reporter(domain.DeploymentStepUpdate{ID: id, Kind: kind, Status: domain.DeploymentStepRunning}); err != nil {
			return err
		}
	}
	command := commandInGroup(ctx, argv)
	command.Dir = directory
	command.Env = append(inheritedRuntimeEnvironment(), environment(values)...)
	var output limitedBuffer
	command.Stdout = &output
	command.Stderr = &output
	commandErr := command.Run()
	logs := output.String()
	status := domain.DeploymentStepSucceeded
	message := ""
	if commandErr != nil {
		status = domain.DeploymentStepFailed
		message = commandErr.Error()
	}
	if reporter != nil {
		if err := reporter(domain.DeploymentStepUpdate{ID: id, Kind: kind, Status: status, Logs: logs, Error: message}); err != nil {
			return errors.Join(commandErr, err)
		}
	}
	if commandErr != nil {
		return fmt.Errorf("process failed: %w%s", commandErr, errorLogs(logs))
	}
	return nil
}

type limitedBuffer struct {
	buffer    bytes.Buffer
	truncated bool
}

func (b *limitedBuffer) Write(value []byte) (int, error) {
	remaining := maxLogs - b.buffer.Len()
	if remaining > 0 {
		written := len(value)
		if written > remaining {
			written = remaining
			b.truncated = true
		}
		_, _ = b.buffer.Write(value[:written])
	} else {
		b.truncated = true
	}
	return len(value), nil
}

func (b *limitedBuffer) String() string {
	value := b.buffer.String()
	if b.truncated {
		value += "\n[logs truncated]\n"
	}
	return value
}

func (r *ProcessRunner) Execute(parent context.Context, run domain.RunnableRun) (Result, error) {
	if len(run.Manifest.Runtime.Command) == 0 {
		return Result{}, errors.New("runtime command is empty")
	}
	if len(run.Manifest.Runtime.Egress) > 0 {
		return Result{}, errors.New("runtime.egress requires the husker executor; the process executor cannot enforce network policy")
	}
	ctx, cancel := withAttemptTimeout(parent, run.Manifest.Execution.TimeoutDuration())
	defer cancel()
	resolved, err := resolveRuntimeEnvironment(parent, r.secrets, run.Manifest.Runtime)
	if err != nil {
		return Result{}, err
	}
	redactor := newLogRedactor(resolved.secrets)

	runDirectory, err := os.MkdirTemp("", "werkt-run-")
	if err != nil {
		return Result{}, fmt.Errorf("create run directory: %w", err)
	}
	defer os.RemoveAll(runDirectory) //nolint:errcheck
	eventPath := filepath.Join(runDirectory, "event.json")
	resultPath := filepath.Join(runDirectory, "result.json")
	controlPath := filepath.Join(runDirectory, "control.json")
	statePath := ""
	eventJSON, err := json.Marshal(run.Event)
	if err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(eventPath, eventJSON, 0o600); err != nil {
		return Result{}, fmt.Errorf("write event: %w", err)
	}
	if err := os.WriteFile(controlPath, []byte("{}"), 0o600); err != nil {
		return Result{}, fmt.Errorf("initialize run control: %w", err)
	}
	if run.Manifest.Execution.State.Enabled {
		statePath = filepath.Join(runDirectory, "state.json")
		state := run.State
		if len(state) == 0 {
			state = json.RawMessage(`{}`)
		}
		if _, err := validateAutomationState(state, r.maxStateBytes); err != nil {
			return Result{}, fmt.Errorf("initialize automation state: %w", err)
		}
		if err := os.WriteFile(statePath, state, 0o600); err != nil {
			return Result{}, fmt.Errorf("write automation state: %w", err)
		}
	}

	command := commandInGroup(ctx, run.Manifest.Runtime.Command)
	command.Dir = run.ArtifactPath
	if run.Manifest.Runtime.Language == "python" {
		// Imports must leave the attested tree intact for the next run.
		resolved.values["PYTHONDONTWRITEBYTECODE"] = "1"
	}
	resolved.values["WERKT_STATE_MAX_BYTES"] = fmt.Sprint(r.maxStateBytes)
	command.Env = append(inheritedRuntimeEnvironment(), runtimeEnvironment(run, eventPath, resultPath, controlPath, statePath, resolved.values)...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	commandErr := command.Run()
	logs := formatLogs(redactor.Redact(stdout.String()), redactor.Redact(stderr.String()))
	if ctx.Err() != nil {
		return Result{Logs: logs}, attemptEnded(ctx, run.Manifest.Execution.TimeoutDuration())
	}
	if commandErr != nil {
		var exitError *exec.ExitError
		if errors.As(commandErr, &exitError) {
			if reason := automationExitReason(run.Manifest.Execution, exitError.ExitCode()); reason != nil {
				return Result{Logs: logs}, fmt.Errorf("automation process exited with code %d: %w", exitError.ExitCode(), reason)
			}
		}
		return Result{Logs: logs}, fmt.Errorf("automation process failed: %w", redactor.Error(commandErr))
	}

	resultJSON, err := os.ReadFile(resultPath)
	if errors.Is(err, os.ErrNotExist) {
		resultJSON = []byte("{}")
	} else if err != nil {
		return Result{Logs: logs}, fmt.Errorf("read automation result: %w", err)
	}
	if !json.Valid(resultJSON) {
		return Result{Logs: logs}, errors.New("automation result is not valid JSON")
	}
	result := Result{Output: resultJSON, Logs: logs}
	controlJSON, err := readBoundedFile(controlPath, MaxRunControlBytes)
	if err != nil {
		return Result{Logs: logs}, fmt.Errorf("read run control: %w", err)
	}
	result.Control, err = validateRunControl(controlJSON, time.Now().UTC())
	if err != nil {
		return Result{Logs: logs}, err
	}
	if statePath != "" {
		stateJSON, err := readBoundedFile(statePath, r.maxStateBytes)
		if err != nil {
			return Result{Logs: logs}, fmt.Errorf("read automation state: %w", err)
		}
		result.State, err = validateAutomationState(stateJSON, r.maxStateBytes)
		if err != nil {
			return Result{Logs: logs}, err
		}
	}
	return result, nil
}

func readBoundedFile(path string, maxBytes int) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > int64(maxBytes) {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(value) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return value, nil
}

func runtimeEnvironment(run domain.RunnableRun, eventPath, resultPath, controlPath, statePath string, values map[string]string) []string {
	reserved := map[string]string{
		"WERKT_AUTOMATION_ID": run.AutomationID,
		"WERKT_REVISION_ID":   run.RevisionID,
		"WERKT_RUN_ID":        run.ID,
		"WERKT_EVENT_PATH":    eventPath,
		"WERKT_RESULT_PATH":   resultPath,
		"WERKT_CONTROL_PATH":  controlPath,
	}
	if statePath != "" {
		reserved["WERKT_STATE_PATH"] = statePath
		reserved["WERKT_STATE_VERSION"] = fmt.Sprintf("%d", run.StateVersion)
	}
	for key, value := range reserved {
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

func inheritedRuntimeEnvironment() []string {
	keys := []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "SYSTEMROOT"}
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, exists := os.LookupEnv(key); exists {
			values = append(values, key+"="+value)
		}
	}
	return values
}

func environment(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}

func formatLogs(stdout, stderr string) string {
	var result strings.Builder
	if stdout != "" {
		result.WriteString("[stdout]\n")
		result.WriteString(stdout)
		if !strings.HasSuffix(stdout, "\n") {
			result.WriteByte('\n')
		}
	}
	if stderr != "" {
		result.WriteString("[stderr]\n")
		result.WriteString(stderr)
		if !strings.HasSuffix(stderr, "\n") {
			result.WriteByte('\n')
		}
	}
	value := result.String()
	if len(value) > maxLogs {
		value = value[:maxLogs] + "\n[logs truncated]\n"
	}
	return value
}
