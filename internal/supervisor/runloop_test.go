package supervisor

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kahiteam/kahi/internal/config"
	"github.com/kahiteam/kahi/internal/events"
	"github.com/kahiteam/kahi/internal/process"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testSupervisor() *Supervisor {
	autostart := true
	cfg := &config.Config{
		Supervisor: config.SupervisorConfig{
			ShutdownTimeout: 5,
		},
		Programs: map[string]config.ProgramConfig{
			"web": {
				Command:       "/bin/echo hello",
				NumprocsStart: 0,
				Numprocs:      1,
				Priority:      999,
				Autostart:     &autostart,
				Autorestart:   "unexpected",
				Startsecs:     0,
				Startretries:  3,
				Exitcodes:     []int{0},
				Stopsignal:    "TERM",
				Stopwaitsecs:  10,
			},
		},
	}

	return New(SupervisorConfig{
		Config:     cfg,
		ConfigPath: "/nonexistent/kahi.toml",
		Logger:     discardLogger(),
	})
}

func TestNewSupervisor(t *testing.T) {
	s := testSupervisor()
	if s == nil {
		t.Fatal("expected non-nil supervisor")
	}
	if s.config == nil {
		t.Fatal("expected non-nil config")
	}
	if s.manager == nil {
		t.Fatal("expected non-nil manager")
	}
	if s.bus == nil {
		t.Fatal("expected non-nil bus")
	}
	if s.shutdownCh == nil {
		t.Fatal("expected non-nil shutdownCh")
	}
	if s.doneCh == nil {
		t.Fatal("expected non-nil doneCh")
	}
}

func TestSupervisorManager(t *testing.T) {
	s := testSupervisor()
	mgr := s.Manager()
	if mgr == nil {
		t.Fatal("expected non-nil manager")
	}
}

func TestSupervisorBus(t *testing.T) {
	s := testSupervisor()
	bus := s.Bus()
	if bus == nil {
		t.Fatal("expected non-nil bus")
	}
}

func TestSupervisorPID(t *testing.T) {
	s := testSupervisor()
	pid := s.PID()
	if pid != os.Getpid() {
		t.Fatalf("PID() = %d, want %d", pid, os.Getpid())
	}
}

func TestSupervisorVersion(t *testing.T) {
	s := testSupervisor()
	v := s.Version()
	if v == nil {
		t.Fatal("expected non-nil version map")
	}
	if _, ok := v["version"]; !ok {
		t.Fatal("expected 'version' key in version map")
	}
}

func TestSupervisorDone(t *testing.T) {
	s := testSupervisor()
	ch := s.Done()
	if ch == nil {
		t.Fatal("expected non-nil done channel")
	}
	// Channel should not be closed yet.
	select {
	case <-ch:
		t.Fatal("done channel should not be closed before shutdown")
	default:
	}
}

func TestSupervisorShutdown(t *testing.T) {
	s := testSupervisor()

	if s.IsShuttingDown() {
		t.Fatal("should not be shutting down initially")
	}

	s.Shutdown()

	if !s.IsShuttingDown() {
		t.Fatal("should be shutting down after Shutdown()")
	}
}

func TestSupervisorShutdownIdempotent(t *testing.T) {
	s := testSupervisor()
	s.Shutdown()
	// Second call should not panic.
	s.Shutdown()

	if !s.IsShuttingDown() {
		t.Fatal("should remain shutting down")
	}
}

func TestSupervisorGetConfig(t *testing.T) {
	s := testSupervisor()
	cfg := s.GetConfig()
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
	c, ok := cfg.(*config.Config)
	if !ok {
		t.Fatal("expected config to be *config.Config")
	}
	if c.Supervisor.ShutdownTimeout != 5 {
		t.Fatalf("ShutdownTimeout = %d, want 5", c.Supervisor.ShutdownTimeout)
	}
}

func TestSupervisorIsReady(t *testing.T) {
	s := testSupervisor()
	// Load config to create processes.
	s.manager.LoadConfig(s.config)
	s.autostarted.Store(true)

	// Processes start in STOPPED state, not RUNNING. So with autostart=true
	// processes, IsReady should be false until they reach RUNNING.
	// STOPPED after autostart is failing, not pending: it will not come up
	// by itself.
	pending, failing, err := s.Readiness(nil)
	if err != nil || len(pending) != 0 || len(failing) == 0 {
		t.Fatalf("Readiness = %v, %v, %v; want the stopped autostart processes failing", pending, failing, err)
	}
}

func TestSupervisorIsReadyNoAutostart(t *testing.T) {
	autostart := false
	cfg := &config.Config{
		Supervisor: config.SupervisorConfig{ShutdownTimeout: 5},
		Programs: map[string]config.ProgramConfig{
			"worker": {
				Command:      "/bin/echo",
				Numprocs:     1,
				Priority:     999,
				Autostart:    &autostart,
				Autorestart:  "false",
				Stopsignal:   "TERM",
				Stopwaitsecs: 10,
				Exitcodes:    []int{0},
			},
		},
	}

	s := New(SupervisorConfig{Config: cfg, Logger: discardLogger()})
	s.manager.LoadConfig(cfg)

	// No autostart processes means IsReady should be true.
	if pending, failing, err := s.Readiness(nil); err != nil || len(pending)+len(failing) != 0 {
		t.Fatalf("Readiness = %v, %v, %v; want ready with no autostart processes", pending, failing, err)
	}
}

func TestSupervisorCheckReadyMissing(t *testing.T) {
	s := testSupervisor()
	s.manager.LoadConfig(s.config)

	_, _, err := s.Readiness([]string{"nonexistent"})
	if err == nil {
		t.Fatal("expected error for nonexistent process")
	}
}

func TestSupervisorCheckReadyPending(t *testing.T) {
	s := testSupervisor()
	s.manager.LoadConfig(s.config)
	s.autostarted.Store(true)

	pending, failing, err := s.Readiness([]string{"web"})
	if err != nil {
		t.Fatal(err)
	}
	// web is in STOPPED state.
	if len(pending) != 0 || len(failing) != 1 || failing[0] != "web" {
		t.Fatalf("pending = %v, failing = %v; want web failing", pending, failing)
	}
}

// Between LoadConfig and AutostartAll the API already answers (#317): a
// stopped autostart process is pending then, not failing, while one with
// autostart = false is not listed and stays failing when named.
func TestSupervisorReadinessBeforeAutostart(t *testing.T) {
	s := testSupervisor()
	s.manager.LoadConfig(s.config)

	pending, failing, err := s.Readiness(nil)
	if err != nil || len(failing) != 0 || len(pending) == 0 {
		t.Fatalf("Readiness = %v, %v, %v; want the autostart processes pending", pending, failing, err)
	}
	if pending, failing, err := s.Readiness([]string{"web"}); err != nil || len(failing) != 0 || len(pending) != 1 {
		t.Fatalf("Readiness(web) = %v, %v, %v; want web pending", pending, failing, err)
	}
}

// Loaded is open until Run has loaded the config, then closed, before the
// supervisor reports itself running.
func TestSupervisorLoadedClosedByRun(t *testing.T) {
	s := testSupervisor()
	select {
	case <-s.Loaded():
		t.Fatal("Loaded closed before Run")
	default:
	}
	running := make(chan int, 1)
	s.onRunning = func() {
		select {
		case <-s.Loaded():
			running <- len(s.manager.Processes())
		default:
			running <- -1
		}
	}
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	select {
	case n := <-running:
		if n <= 0 {
			t.Fatalf("at onRunning: Loaded closed = %v, processes = %d", n >= 0, n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not report running")
	}
	s.Shutdown()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after Shutdown")
	}
}

func TestHandleSignalTerminates(t *testing.T) {
	var s *Supervisor

	tests := []os.Signal{
		syscall.SIGTERM,
		syscall.SIGINT,
		syscall.SIGQUIT,
	}

	for _, sig := range tests {
		// Create fresh supervisor for each test.
		s = testSupervisor()
		if !s.handleSignal(sig) {
			t.Fatalf("handleSignal(%v) = false, want true (should trigger shutdown)", sig)
		}
	}
}

func TestHandleSignalNonTerminal(t *testing.T) {
	s := testSupervisor()
	s.manager.LoadConfig(s.config)

	// SIGUSR2 should not trigger shutdown.
	if s.handleSignal(syscall.SIGUSR2) {
		t.Fatal("SIGUSR2 should not trigger shutdown")
	}

	// SIGCHLD should not trigger shutdown.
	if s.handleSignal(syscall.SIGCHLD) {
		t.Fatal("SIGCHLD should not trigger shutdown")
	}
}

func TestHandleSignalUnknown(t *testing.T) {
	s := testSupervisor()
	// An unknown signal should return false.
	if s.handleSignal(syscall.SIGPIPE) {
		t.Fatal("unknown signal should not trigger shutdown")
	}
}

func TestHandleLogReopen(t *testing.T) {
	s := testSupervisor()
	// With no captures, this should be a no-op.
	s.handleLogReopen()
}

func TestHandleSigchld(t *testing.T) {
	s := testSupervisor()
	s.manager.LoadConfig(s.config)
	// handleSigchld should not panic with no children.
	s.handleSigchld()
}

func TestRunShutdownImmediately(t *testing.T) {
	cfg := &config.Config{
		Supervisor: config.SupervisorConfig{ShutdownTimeout: 1},
		Programs:   map[string]config.ProgramConfig{},
	}

	s := New(SupervisorConfig{
		Config: cfg,
		Logger: discardLogger(),
	})

	// Trigger shutdown from another goroutine.
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.Shutdown()
	}()

	err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	// Done channel should be closed.
	select {
	case <-s.Done():
	default:
		t.Fatal("done channel should be closed after Run returns")
	}
}

func TestRunPublishesEvents(t *testing.T) {
	cfg := &config.Config{
		Supervisor: config.SupervisorConfig{ShutdownTimeout: 1},
		Programs:   map[string]config.ProgramConfig{},
	}

	s := New(SupervisorConfig{
		Config: cfg,
		Logger: discardLogger(),
	})

	var mu sync.Mutex
	var got []string
	record := func(e events.Event) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, string(e.Type)+" "+e.Data["from_state"]+">"+e.Data["state"])
	}
	s.bus.SubscribeQueue("test", []events.EventType{events.SupervisorStateRunning, events.SupervisorStateStopping}, events.QueueSize, record, nil)

	go func() {
		time.Sleep(50 * time.Millisecond)
		s.Shutdown()
		s.Shutdown() // a second request publishes nothing more
	}()

	_ = s.Run()
	s.bus.Flush()

	// Once per state change, each naming the state it left (FUNC-052, #154).
	mu.Lock()
	defer mu.Unlock()
	want := []string{"SUPERVISOR_STATE_RUNNING STARTING>RUNNING", "SUPERVISOR_STATE_STOPPING RUNNING>STOPPING"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("events %v, want %v", got, want)
	}
}

func TestWaitForShutdownAllStopped(t *testing.T) {
	cfg := &config.Config{
		Supervisor: config.SupervisorConfig{ShutdownTimeout: 1},
		Programs:   map[string]config.ProgramConfig{},
	}

	s := New(SupervisorConfig{
		Config: cfg,
		Logger: discardLogger(),
	})
	s.manager.LoadConfig(cfg)

	// No processes means all are "stopped" immediately.
	start := time.Now()
	s.waitForShutdown()
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("waitForShutdown took %v, expected near-instant", elapsed)
	}
}

func TestConfigDiffBasic(t *testing.T) {
	old := &config.Config{
		Programs: map[string]config.ProgramConfig{
			"web":    {Command: "/bin/web"},
			"worker": {Command: "/bin/worker"},
		},
	}
	new := &config.Config{
		Programs: map[string]config.ProgramConfig{
			"web": {Command: "/bin/web-v2"},
			"api": {Command: "/bin/api"},
		},
	}

	added, changed, removed := process.ConfigDiff(old, new)

	if len(added) != 1 || added[0] != "api" {
		t.Fatalf("added = %v, want [api]", added)
	}
	if len(changed) != 1 || changed[0] != "web" {
		t.Fatalf("changed = %v, want [web]", changed)
	}
	if len(removed) != 1 || removed[0] != "worker" {
		t.Fatalf("removed = %v, want [worker]", removed)
	}
}

// Group add and remove are refused once shutdown has begun (FUNC-011).
func TestGroupChangeDuringShutdown(t *testing.T) {
	cfg := &config.Config{
		Supervisor: config.SupervisorConfig{ShutdownTimeout: 1},
		Programs:   map[string]config.ProgramConfig{},
	}
	s := New(SupervisorConfig{Config: cfg, Logger: discardLogger()})
	s.mu.Lock()
	s.shutting = true
	s.mu.Unlock()
	for name, change := range map[string]func(string) error{"add": s.AddGroup, "remove": func(n string) error { return s.RemoveGroup(n, true) }} {
		if err := change("web"); err == nil || err.Error() != "daemon is shutting down" {
			t.Errorf("%s during shutdown: %v, want 'daemon is shutting down'", name, err)
		}
	}
}
