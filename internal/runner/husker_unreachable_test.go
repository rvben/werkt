package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rvben/werkt/internal/domain"
)

// outageHusker runs whole attempts and can lose its connection around any
// request. It keeps the VMs it made, so a test sees what an outage leaves
// behind, and counts how often the automation's own command ran.
type outageHusker struct {
	t  *testing.T
	mu sync.Mutex
	// dropBefore loses the request of this step, dropAfter loses its response.
	// The connection stays down for every later request.
	dropBefore string
	dropAfter  string
	// refuseAfter answers this step and refuses every later connection.
	refuseAfter string
	// hangAt keeps this step waiting until the caller gives up.
	hangAt string
	// connectingAfter answers this step and lets every later connection hang, as
	// a host does that is switched off or drops packets.
	connectingAfter string
	dropping        bool
	refusing        bool
	connecting      bool
	// keepAlive serves every request over one connection.
	keepAlive      bool
	vms            map[string]bool
	steps          []string
	automationRuns int
}

func (h *outageHusker) step(request *http.Request, body map[string]any) string {
	switch {
	case request.URL.Path == "/v1/images/import-oci":
		return "import"
	case strings.HasPrefix(request.URL.Path, "/v1/images/"):
		return "image"
	case request.Method == http.MethodDelete:
		return "delete"
	case strings.HasSuffix(request.URL.Path, "/ready"):
		return "ready"
	case strings.HasSuffix(request.URL.Path, "/files/write"):
		return "write " + path.Base(body["path"].(string))
	case strings.HasSuffix(request.URL.Path, "/files/read"):
		return "read " + path.Base(body["path"].(string))
	case strings.HasSuffix(request.URL.Path, "/exec"):
		return "exec " + body["command"].(string)
	default:
		return "create"
	}
}

func (h *outageHusker) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	body := map[string]any{}
	if request.Method == http.MethodPost {
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			h.t.Errorf("decode request: %v", err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	step := h.step(request, body)
	if strings.HasSuffix(step, ".tar.gz") {
		step = "write archive"
	}
	if step == h.dropBefore {
		h.dropping = true
	}
	if h.dropping {
		dropConnection(h.t, response)
		return
	}
	if step == h.hangAt {
		h.mu.Unlock()
		<-request.Context().Done()
		h.mu.Lock()
		return
	}
	h.steps = append(h.steps, step)
	status, answer := h.answer(step, request, body)
	if step == h.dropAfter {
		h.dropping = true
		dropConnection(h.t, response)
		return
	}
	if step == h.refuseAfter {
		h.refusing = true
	}
	if step == h.connectingAfter {
		h.connecting = true
	}
	if answer == nil {
		response.WriteHeader(status)
		return
	}
	writeJSONStatus(h.t, response, status, answer)
}

func (h *outageHusker) answer(step string, request *http.Request, body map[string]any) (int, any) {
	switch {
	case step == "image":
		return http.StatusNotFound, map[string]string{"kind": "image_not_found"}
	case step == "import":
		return http.StatusCreated, imageResponse{Name: body["name"].(string), SourcePath: "oci://" + body["reference"].(string)}
	case step == "create":
		name := body["name"].(string)
		if h.vms[name] {
			return http.StatusConflict, map[string]string{"kind": "vm_already_exists"}
		}
		h.vms[name] = true
		return http.StatusCreated, nil
	case step == "delete":
		name := path.Base(request.URL.Path)
		if !h.vms[name] {
			return http.StatusNotFound, map[string]string{"kind": "vm_not_found"}
		}
		delete(h.vms, name)
		return http.StatusNoContent, nil
	case step == "ready":
		return http.StatusOK, map[string]any{"ready": true}
	case strings.HasPrefix(step, "write "):
		data, err := base64.StdEncoding.DecodeString(body["data"].(string))
		if err != nil {
			h.t.Errorf("decode file: %v", err)
		}
		return http.StatusOK, map[string]any{"bytes_written": len(data)}
	case strings.HasPrefix(step, "read "):
		return http.StatusOK, map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("{}")), "size": 2, "total_size": 2}
	case step == "exec ./automation":
		h.automationRuns++
		return http.StatusOK, execResponse{}
	default:
		return http.StatusOK, execResponse{}
	}
}

// restore ends the outage.
func (h *outageHusker) restore() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropBefore, h.dropAfter, h.refuseAfter, h.hangAt, h.connectingAfter = "", "", "", "", ""
	h.dropping, h.refusing, h.connecting = false, false, false
	h.steps = nil
}

func (h *outageHusker) seen() (steps []string, vms, automationRuns int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.steps...), len(h.vms), h.automationRuns
}

// refusingAddress refuses connections: nothing listens on port 1, and the system
// never hands it out, unlike the port of a listener that was just closed.
const refusingAddress = "127.0.0.1:1"

// newOutageRunner connects anew for every request, unless the husker keeps the
// connection. It gets a real connection refusal while the husker refuses, and no
// answer at all while it is connecting.
func newOutageRunner(t *testing.T, husker *outageHusker, config HuskerConfig) (*HuskerRunner, *recordingSleeper) {
	t.Helper()
	husker.t, husker.vms = t, map[string]bool{}
	server := httptest.NewServer(husker)
	t.Cleanup(server.Close)
	if config.ProvisionTimeout == 0 {
		config.ProvisionTimeout = time.Minute
	}
	runner, sleeper := newTestHuskerRunner(t, server, config)
	runner.client = &http.Client{Transport: &http.Transport{
		DisableKeepAlives: !husker.keepAlive,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			husker.mu.Lock()
			if husker.refusing {
				address = refusingAddress
			}
			connecting := husker.connecting
			husker.mu.Unlock()
			if connecting {
				<-ctx.Done()
				return nil, &net.OpError{Op: "dial", Net: network, Err: ctx.Err()}
			}
			return new(net.Dialer).DialContext(ctx, network, address)
		},
	}}
	return runner, sleeper
}

func outageRun(t *testing.T) domain.RunnableRun {
	t.Helper()
	return domain.RunnableRun{
		Run:          domain.Run{ID: "run_outage", Attempt: 1},
		ArtifactPath: t.TempDir(),
		Manifest: domain.Manifest{
			Runtime:   domain.Runtime{Image: "alpine@sha256:" + strings.Repeat("e", 64), Command: []string{"./automation"}},
			Execution: domain.Execution{Timeout: "1m"},
		},
	}
}

func TestHuskerRunWaitsWhenTheConnectionIsLostBeforeTheAutomationStarts(t *testing.T) {
	cases := map[string]*outageHusker{
		"refused from the start":        {refusing: true},
		"refused at VM creation":        {refuseAfter: "import"},
		"refused at automation command": {refuseAfter: "write control.json"},
		"VM creation response lost":     {dropAfter: "create"},
	}
	for _, step := range []string{
		"image", "import", "create", "ready", "write archive", "exec /bin/mkdir", "exec /bin/tar",
		"write event.json", "write result.json", "write control.json",
	} {
		cases["dropped at "+step] = &outageHusker{dropBefore: step}
	}
	for name, husker := range cases {
		t.Run(name, func(t *testing.T) {
			runner, _ := newOutageRunner(t, husker, HuskerConfig{})
			_, err := runner.Execute(context.Background(), outageRun(t))
			if !errors.Is(err, domain.ErrRunnerUnreachable) {
				t.Fatalf("error = %v, want the runner reported unreachable", err)
			}
			if _, _, runs := husker.seen(); runs != 0 {
				t.Fatalf("automation ran %d times before the run was sent back to wait", runs)
			}
		})
	}
}

// A host that is switched off refuses nothing. Connecting to it lasts until the
// step has no time left, and the run waits for it all the same.
func TestHuskerRunWaitsWhenConnectingOutlastsTheStep(t *testing.T) {
	const budget = 300 * time.Millisecond
	for name, tc := range map[string]struct {
		husker *outageHusker
		lost   bool
		step   string
	}{
		"from the start":                {&outageHusker{connecting: true}, false, "prepare husker runtime image"},
		"removing the VM of its wait":   {&outageHusker{connecting: true}, true, "remove VM"},
		"at VM creation":                {&outageHusker{connectingAfter: "import"}, false, "create husker VM"},
		"while the VM starts":           {&outageHusker{connectingAfter: "create"}, false, "wait for husker VM"},
		"last upload before it started": {&outageHusker{connectingAfter: "write result.json"}, false, "initialize run control"},
	} {
		t.Run(name, func(t *testing.T) {
			runner, _ := newOutageRunner(t, tc.husker, HuskerConfig{ProvisionTimeout: budget, CleanupTimeout: budget})
			run := outageRun(t)
			run.LostRunner = tc.lost
			var verified []string
			_, err := NewVerifyingExecutor(runner, recordingVerifier{calls: &verified}).Execute(context.Background(), run)
			if !errors.Is(err, domain.ErrRunnerUnreachable) || !strings.Contains(err.Error(), tc.step) {
				t.Fatalf("error = %v, want the runner reported unreachable at %q", err, tc.step)
			}
			if _, _, runs := tc.husker.seen(); runs != 0 {
				t.Fatalf("automation ran %d times before the run was sent back to wait", runs)
			}
		})
	}
}

// Once the automation's command may have arrived, repeating it for free could
// repeat its side effects without limit.
func TestHuskerRunDoesNotWaitOnceTheAutomationMayHaveStarted(t *testing.T) {
	for name, tc := range map[string]struct {
		husker *outageHusker
		runs   int
	}{
		"command lost":          {&outageHusker{dropBefore: "exec ./automation"}, 0},
		"command response lost": {&outageHusker{dropAfter: "exec ./automation"}, 1},
		"command response lost on a kept connection": {&outageHusker{dropAfter: "exec ./automation", keepAlive: true}, 1},
		"result lost":    {&outageHusker{dropBefore: "read result.json"}, 1},
		"result refused": {&outageHusker{refuseAfter: "exec ./automation"}, 1},
		"control lost":   {&outageHusker{dropBefore: "read control.json"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			runner, _ := newOutageRunner(t, tc.husker, HuskerConfig{})
			_, err := runner.Execute(context.Background(), outageRun(t))
			if err == nil || errors.Is(err, domain.ErrRunnerUnreachable) {
				t.Fatalf("error = %v, want an ordinary failed attempt", err)
			}
			if _, _, runs := tc.husker.seen(); runs != tc.runs {
				t.Fatalf("automation ran %d times, want %d", runs, tc.runs)
			}
		})
	}
}

func TestHuskerRunThatWaitedReplacesTheVMItsAttemptLeftBehind(t *testing.T) {
	husker := &outageHusker{dropAfter: "create"}
	runner, _ := newOutageRunner(t, husker, HuskerConfig{})
	var verified []string
	executor := NewVerifyingExecutor(runner, recordingVerifier{calls: &verified})
	run := outageRun(t)
	if _, err := executor.Execute(context.Background(), run); !errors.Is(err, domain.ErrRunnerUnreachable) {
		t.Fatalf("error during the outage = %v, want the runner reported unreachable", err)
	}
	if _, vms, _ := husker.seen(); vms != 1 {
		t.Fatalf("VMs after the lost response = %d, want the one husker made", vms)
	}

	husker.restore()
	run.LostRunner = true
	if _, err := executor.Execute(context.Background(), run); err != nil {
		t.Fatalf("attempt after the outage: %v", err)
	}
	steps, vms, runs := husker.seen()
	if len(steps) == 0 || steps[0] != "delete" {
		t.Fatalf("steps = %v, want the leftover VM removed first", steps)
	}
	if runs != 1 || vms != 0 {
		t.Fatalf("automation runs = %d, VMs left = %d; want 1 and 0", runs, vms)
	}
}

func TestHuskerRunKeepsWaitingWhileItsLeftoverVMCannotBeRemoved(t *testing.T) {
	husker := &outageHusker{refusing: true}
	runner, _ := newOutageRunner(t, husker, HuskerConfig{})
	var verified []string
	run := outageRun(t)
	run.LostRunner = true
	_, err := NewVerifyingExecutor(runner, recordingVerifier{calls: &verified}).Execute(context.Background(), run)
	if !errors.Is(err, domain.ErrRunnerUnreachable) || !strings.Contains(err.Error(), attemptVMName(run.ID, run.Attempt)) {
		t.Fatalf("error = %v, want an unreachable runner and the VM that may remain", err)
	}
	if len(verified) != 0 {
		t.Fatal("the attempt went on without confirming its VM was gone")
	}
}

func TestHuskerDoesNotCleanUpAVMWhoseCreationWasNeverSent(t *testing.T) {
	husker := &outageHusker{refuseAfter: "import"}
	runner, sleeper := newOutageRunner(t, husker, HuskerConfig{})
	_, err := runner.Execute(context.Background(), outageRun(t))
	if !errors.Is(err, domain.ErrRunnerUnreachable) || !strings.Contains(err.Error(), "create husker VM") {
		t.Fatalf("error = %v, want an unreachable runner at VM creation", err)
	}
	if delays := sleeper.recorded(); len(delays) != 0 {
		t.Fatalf("retry delays = %v; nothing was sent, so there is nothing to clean up", delays)
	}
}

func TestHuskerRunCutShortDuringAnOutageIsNotSentBackToWait(t *testing.T) {
	t.Run("shutdown", func(t *testing.T) {
		husker := &outageHusker{refusing: true}
		runner, _ := newOutageRunner(t, husker, HuskerConfig{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runner.sleep = func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		}
		_, err := runner.Execute(ctx, outageRun(t))
		if !errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrRunnerUnreachable) {
			t.Fatalf("error = %v, want an interruption", err)
		}
	})
	for name, husker := range map[string]*outageHusker{
		"shutdown while connecting":                 {connecting: true},
		"shutdown while connecting for the command": {connectingAfter: "write control.json"},
	} {
		t.Run(name, func(t *testing.T) {
			runner, _ := newOutageRunner(t, husker, HuskerConfig{CleanupTimeout: 100 * time.Millisecond})
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(300*time.Millisecond, cancel)
			_, err := runner.Execute(ctx, outageRun(t))
			if !errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrRunnerUnreachable) {
				t.Fatalf("error = %v, want an interruption", err)
			}
		})
	}
	t.Run("no time left to connect", func(t *testing.T) {
		runner, _ := newOutageRunner(t, &outageHusker{}, HuskerConfig{ProvisionTimeout: time.Nanosecond})
		// A run with prepared tools starts with a request. One with an image first
		// waits for its turn to import it, and may run out of time there.
		run := outageRun(t)
		run.Manifest.Runtime.Image = ""
		run.Manifest.Runtime.Tools = map[string]string{"python": "3.13.7"}
		run.Manifest.Runtime.ResolvedTools = &domain.ResolvedToolEnvironment{Image: "tools", ImageDigest: "sha256:" + strings.Repeat("e", 64)}
		_, err := runner.Execute(context.Background(), run)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrRunnerUnreachable) {
			t.Fatalf("error = %v, want a step that ran out of time", err)
		}
	})
	t.Run("provision timeout", func(t *testing.T) {
		husker := &outageHusker{hangAt: "ready"}
		runner, _ := newOutageRunner(t, husker, HuskerConfig{ProvisionTimeout: 500 * time.Millisecond})
		_, err := runner.Execute(context.Background(), outageRun(t))
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrRunnerUnreachable) {
			t.Fatalf("error = %v, want a step that ran out of time", err)
		}
	})
}

func TestHuskerBuildsDoNotWaitForAnUnreachableRunner(t *testing.T) {
	for _, name := range []string{"build", "tool preparation"} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				dropConnection(t, response)
			}))
			defer server.Close()
			runner := newCreatorRunner(t, &fakeHusker{t: t})
			runner.baseURL = server.URL
			if err := vmCreators[name](t, runner); err == nil || errors.Is(err, domain.ErrRunnerUnreachable) {
				t.Fatalf("error = %v, want the build to fail as before", err)
			}
		})
	}
}
