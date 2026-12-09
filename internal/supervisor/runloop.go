package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kahiteam/kahi/internal/config"
	"github.com/kahiteam/kahi/internal/events"
	"github.com/kahiteam/kahi/internal/process"
	"github.com/kahiteam/kahi/internal/version"
	"golang.org/x/sys/unix"
)

// Supervisor is the main daemon run loop.
type Supervisor struct {
	mu         sync.Mutex
	config     *config.Config
	configPath string
	manager    *process.Manager
	bus        *events.Bus
	webhooks   *events.WebhookManager
	ticker     *events.Ticker
	signals    *SignalQueue
	logger     *slog.Logger
	shutting   bool
	// pid1 is set when Kahi runs as PID 1 (a container's init): orphaned
	// processes are then reparented to it and reaped like its own (FUNC-065).
	pid1       bool
	shutdownCh chan struct{}
	doneCh     chan struct{}

	// reopenDaemonLog reopens the daemon's own log file; nil when logging
	// to stdout.
	reopenDaemonLog func() error
	setLogLevel     func(level string) error
	onRunning       func()

	// reloadMu serializes reloads. A reload waits for changed programs to
	// stop, so it never holds mu, which /healthz and shutdown need.
	reloadMu sync.Mutex
	// reloadQueued is set while a SIGHUP reload waits for reloadMu, so
	// SIGHUPs meanwhile coalesce into it (#136).
	reloadQueued atomic.Bool

	// loadedCh is closed once Run has loaded the config (Loaded);
	// autostarted is set once AutostartAll has returned (Readiness).
	loadedCh    chan struct{}
	autostarted atomic.Bool

	// startupWeb is the [server.web] the daemon started with. The UI is
	// built once at startup, so reloads compare against this value.
	startupWeb config.WebServerConfig
	// startupMetrics is the [server.metrics] the daemon started with; the
	// route is mounted once at startup (FUNC-060).
	startupMetrics config.MetricsServerConfig
	// started is when the supervisor was created, for its uptime metric.
	started time.Time
	// reloads counts reload attempts for the metrics; nil when off.
	reloads ReloadRecorder
}

// ReloadRecorder counts config reload attempts (FUNC-062, ADR-049).
type ReloadRecorder interface {
	ReloadAttempt(failed bool)
}

// SetReloadRecorder counts every reload attempt from now on, applied or
// rejected; dry runs are not counted. Call it before Run.
func (s *Supervisor) SetReloadRecorder(r ReloadRecorder) { s.reloads = r }

// Uptime is the time since the supervisor was created.
func (s *Supervisor) Uptime() time.Duration { return time.Since(s.started) }

// WebhookBreakers returns, per webhook name, whether its circuit breaker is
// open (FUNC-060).
func (s *Supervisor) WebhookBreakers() map[string]bool { return s.webhooks.Breakers() }

// SupervisorConfig configures the supervisor.
type SupervisorConfig struct {
	Config     *config.Config
	ConfigPath string
	Logger     *slog.Logger
	// ReopenDaemonLog reopens the daemon's own log file on SIGUSR2; nil when
	// the daemon logs to stdout.
	ReopenDaemonLog func() error
	// SetLogLevel changes the daemon log's level on reload; nil leaves it.
	SetLogLevel func(level string) error
	// OnRunning, if set, is called once the main loop is about to run: the
	// PID file is written and processes are started. kahi daemon -d uses it
	// to report a successful start to the parent (FUNC-064).
	OnRunning func()
	// Stdout and Stderr receive, as JSON lines, the output of process
	// streams that have no log file (FUNC-018); nil drops it.
	Stdout io.Writer
	Stderr io.Writer
}

// New creates a supervisor.
func New(cfg SupervisorConfig) *Supervisor {
	bus := events.NewBus(cfg.Logger)
	spawner := &process.ExecSpawner{}
	mgr := process.NewManager(spawner, bus, cfg.Logger)
	mgr.SetOutput(cfg.Stdout, cfg.Stderr)
	if cfg.Config != nil {
		mgr.SetSyslogAddress(cfg.Config.Supervisor.SyslogAddress)
	}

	var startupWeb config.WebServerConfig
	var startupMetrics config.MetricsServerConfig
	if cfg.Config != nil {
		startupWeb = cfg.Config.Server.Web
		startupMetrics = cfg.Config.Server.Metrics
	}

	return &Supervisor{
		startupWeb:     startupWeb,
		startupMetrics: startupMetrics,
		started:        time.Now(),
		config:         cfg.Config,
		configPath:     cfg.ConfigPath,
		manager:        mgr,
		bus:            bus,
		webhooks:       events.NewWebhookManager(bus, cfg.Logger),
		logger:         cfg.Logger,
		shutdownCh:     make(chan struct{}),
		doneCh:         make(chan struct{}),
		loadedCh:       make(chan struct{}),

		reopenDaemonLog: cfg.ReopenDaemonLog,
		setLogLevel:     cfg.SetLogLevel,
		onRunning:       cfg.OnRunning,
	}
}

// Manager returns the process manager.
func (s *Supervisor) Manager() *process.Manager { return s.manager }

// Bus returns the event bus.
func (s *Supervisor) Bus() *events.Bus { return s.bus }

// Run starts the supervisor main loop. Blocks until shutdown.
func (s *Supervisor) Run() error {
	// Load processes from config, then let the API answer: it has been
	// listening since before the privilege drop and holds every request
	// until now (#317, ADR-055).
	s.manager.LoadConfig(s.config)
	s.logger.Info("programs loaded", "count", len(s.manager.Processes()))
	close(s.loadedCh)

	// Webhooks subscribe before the first event, so they can receive
	// SUPERVISOR_STATE_RUNNING (FUNC-052, FUNC-056). The manager exists
	// since New: the API, and with it a reload, may run before this.
	s.webhooks.Apply(webhookConfigs(s.config))
	defer s.webhooks.Stop()

	// Start periodic ticks.
	s.ticker = events.NewTicker(s.bus)
	defer s.ticker.Stop()

	// Start signal handler.
	s.signals = NewSignalQueue(s.logger)
	defer s.signals.Stop()

	// Publish supervisor running event. Like process state events it names
	// the state it left (FUNC-052, #154).
	s.bus.Publish(events.Event{
		Type: events.SupervisorStateRunning,
		Data: map[string]string{"state": "RUNNING", "from_state": "STARTING"},
	})

	// Autostart processes.
	s.manager.AutostartAll()
	s.autostarted.Store(true)

	if s.pid1 = os.Getpid() == 1; s.pid1 {
		s.logger.Info("running as PID 1; orphaned processes are reaped")
	}
	s.logger.Info("supervisor running", "pid", os.Getpid())
	if s.onRunning != nil {
		s.onRunning()
	}

	// Main event loop.
	for {
		select {
		case sig := <-s.signals.C:
			if s.handleSignal(sig) {
				goto shutdown
			}
		case <-s.shutdownCh:
			goto shutdown
		}
	}

shutdown:
	s.logger.Info("shutting down")
	// No ticks while processes are stopped (FUNC-054, #147).
	s.ticker.Stop()

	// A signal-driven shutdown arrives here without Shutdown(), which is
	// what sets the flag for the API path. Without it /healthz keeps
	// reporting ok and the API keeps accepting starts while everything stops.
	s.mu.Lock()
	s.shutting = true
	s.mu.Unlock()

	// Publish supervisor stopping event, once: the main loop is left only
	// here.
	s.bus.Publish(events.Event{
		Type: events.SupervisorStateStopping,
		Data: map[string]string{"state": "STOPPING", "from_state": "RUNNING"},
	})

	// Stop one priority level at a time, under one shutdown_timeout.
	s.shutdownProcesses()

	// Close capture writers.
	s.manager.CloseLogs()

	close(s.doneCh)
	s.logger.Info("shutdown complete")
	return nil
}

// handleSignal processes a signal and returns true if shutdown should begin.
func (s *Supervisor) handleSignal(sig os.Signal) bool {
	s.logger.Info("received signal", "signal", signalName(sig))

	switch sig {
	case syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT:
		return true

	case syscall.SIGHUP:
		s.handleReload()
		return false

	case syscall.SIGUSR2:
		s.handleLogReopen()
		return false

	case syscall.SIGCHLD:
		s.handleSigchld()
		return false

	default:
		s.logger.Warn("unhandled signal", "signal", signalName(sig))
		return false
	}
}

// handleReload starts a SIGHUP reload in the background and returns a
// channel that is closed when it finishes (already closed when no reload
// ran). It must not block: the reload waits for changed programs to stop,
// and their exits are reaped by this same main-loop goroutine.
//
// A SIGHUP while a reload runs queues one more, which waits for it and then
// reads the file afresh, so an edit made during a reload is applied. Further
// SIGHUPs while one is queued are covered by it and coalesce (#136).
func (s *Supervisor) handleReload() <-chan struct{} {
	done := make(chan struct{})
	if !s.reloadQueued.CompareAndSwap(false, true) {
		s.logger.Info("reload already queued; SIGHUP coalesced")
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if !s.reloadMu.TryLock() {
			s.logger.Info("reload in progress; another one follows it")
			s.reloadMu.Lock()
		}
		// From here a new SIGHUP queues another reload: this one may have
		// read the file already.
		s.reloadQueued.Store(false)
		defer s.reloadMu.Unlock()
		if _, err := s.applyReload(); err != nil {
			s.logger.Error("reload failed", "error", err)
		}
	}()
	return done
}

// applyReload re-reads the config file and applies the difference through
// Manager.ApplyReload, which keeps running programs running and stopped ones
// stopped.
// The caller holds reloadMu.
func (s *Supervisor) applyReload() (res config.ReloadResult, err error) {
	if s.reloads != nil {
		defer func() { s.reloads.ReloadAttempt(err != nil) }()
	}
	s.mu.Lock()
	if s.shutting {
		s.mu.Unlock()
		s.logger.Warn("ignoring reload during shutdown")
		return config.ReloadResult{}, errors.New("daemon is shutting down")
	}
	oldCfg := s.config
	s.mu.Unlock()

	s.logger.Info("reloading config", "path", s.configPath)
	newCfg, warnings, err := s.loadConfig()
	if err != nil {
		return config.ReloadResult{}, fmt.Errorf("config error: %w", err)
	}
	for _, w := range warnings {
		s.logger.Warn("config warning", "warning", w)
	}

	s.warnWebChange(newCfg)
	s.applyLogChange(oldCfg, newCfg)
	s.warnRestartOnly(oldCfg, newCfg)

	out := s.manager.ApplyReload(oldCfg, newCfg)
	s.webhooks.Apply(webhookConfigs(newCfg))
	s.logger.Info("config reloaded", "added", out.Added, "changed", out.Changed, "removed", out.Removed)

	// Groups and programs that did not stop keep their old processes; record
	// their old config so the next reload sees them as changed or removed
	// again.
	// The new config has no [programs] or [eventlisteners] table when
	// its last entry was removed; those maps are nil then.
	for _, prog := range out.Stuck {
		if old, ok := oldCfg.Programs[prog]; ok {
			if newCfg.Programs == nil {
				newCfg.Programs = make(map[string]config.ProgramConfig)
			}
			newCfg.Programs[prog] = old
		} else if old, ok := oldCfg.EventListeners[prog]; ok {
			if newCfg.EventListeners == nil {
				newCfg.EventListeners = make(map[string]config.EventListenerConfig)
			}
			newCfg.EventListeners[prog] = old
		}
	}
	for _, name := range out.StuckGroups {
		if old, ok := oldCfg.Groups[name]; ok {
			if newCfg.Groups == nil {
				newCfg.Groups = make(map[string]config.GroupConfig)
			}
			newCfg.Groups[name] = old
		}
	}

	s.mu.Lock()
	s.config = newCfg
	s.mu.Unlock()
	return config.ReloadResult{Added: out.Added, Changed: out.Changed, Removed: out.Removed, Warnings: warnings}, nil
}

// PreviewReload reports what a reload would change, and the warnings the
// new config produces, without applying it.
func (s *Supervisor) PreviewReload() (config.ReloadResult, error) {
	newCfg, warnings, err := s.loadConfig()
	if err != nil {
		return config.ReloadResult{}, fmt.Errorf("config error: %w", err)
	}
	s.mu.Lock()
	oldCfg := s.config
	s.mu.Unlock()
	added, changed, removed := s.manager.PlanReload(oldCfg, newCfg)
	return config.ReloadResult{Added: added, Changed: changed, Removed: removed, Warnings: warnings}, nil
}

// AddGroup activates a group the loaded config defines that was removed at
// runtime (kahi ctl add, FUNC-011). It uses the config the daemon last
// loaded, not the file.
func (s *Supervisor) AddGroup(name string) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	cfg, err := s.configForGroupChange()
	if err != nil {
		return err
	}
	return s.manager.ActivateGroup(name, cfg)
}

// RemoveGroup removes a group whose processes are all stopped (kahi ctl
// remove, FUNC-011); with stop it stops them first (--stop). Its config
// stays loaded.
func (s *Supervisor) RemoveGroup(name string, stop bool) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	cfg, err := s.configForGroupChange()
	if err != nil {
		return err
	}
	return s.manager.DeactivateGroup(name, cfg, stop)
}

func (s *Supervisor) configForGroupChange() (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutting {
		return nil, errors.New("daemon is shutting down")
	}
	return s.config, nil
}

func (s *Supervisor) handleLogReopen() {
	s.logger.Info("reopening log files")
	if s.reopenDaemonLog != nil {
		if err := s.reopenDaemonLog(); err != nil {
			s.logger.Error("daemon log reopen failed", "error", err)
		}
	}
	s.manager.ReopenLogs()
	s.logger.Info("log files reopened")
}

func (s *Supervisor) handleSigchld() {
	// Reap all exited children in a loop to handle coalesced SIGCHLD.
	for {
		pid, ws, err := reapChild()
		if err != nil || pid <= 0 {
			break
		}
		status := ws.ExitStatus()
		var sig string
		if ws.Signaled() {
			sig = unix.SignalName(ws.Signal())
		}

		p := s.manager.ProcessByPid(pid)
		if p == nil {
			// As PID 1 every orphan in the container ends up here; that is
			// expected. Otherwise only Kahi's own children can be reaped.
			if s.pid1 {
				s.logger.Debug("reaped orphan", "pid", pid, "status", status, "signal", sig)
			} else {
				s.logger.Warn("reaped unknown child", "pid", pid, "status", status, "signal", sig)
			}
			continue
		}

		s.logger.Debug("reaped child", "pid", pid, "process", p.Name(), "status", status, "signal", sig)
		p.HandleExitStatus(status, sig)
	}
}

// reapChild wraps waitpid with WNOHANG. Returns 0 when no more children.
// The wait status keeps the signal of a process killed by one (#201). It is
// a var so tests can override the reaping behavior.
var reapChild = func() (int, syscall.WaitStatus, error) {
	var ws syscall.WaitStatus
	pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
	if err != nil {
		return 0, 0, err
	}
	return pid, ws, nil
}

// shutdownTimeout reads supervisor.shutdown_timeout under mu: a reload that
// began before shutdown may still replace s.config (#301).
func (s *Supervisor) shutdownTimeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.config.Supervisor.ShutdownTimeout) * time.Second
}

// shutdownProcesses stops the processes one priority level at a time,
// highest first, waiting for each level to stop before the next is
// signalled. One deadline, shutdown_timeout from now, covers all levels; when
// it passes, or a second SIGTERM, SIGINT or SIGQUIT arrives, every remaining
// process is SIGKILLed (FUNC-066, ADR-031).
func (s *Supervisor) shutdownProcesses() {
	deadline := time.Now().Add(s.shutdownTimeout())
	for _, level := range s.manager.ShutdownLevels() {
		var procs []*process.Process
		var names []string
		for _, name := range level.Names {
			p, err := s.manager.GetProcess(name)
			if err != nil {
				continue
			}
			// STOPPED, EXITED and FATAL processes are skipped.
			if st := p.State(); active(st) || st == process.Backoff {
				procs = append(procs, p)
				names = append(names, name)
			}
		}
		if len(procs) == 0 {
			continue
		}
		s.logger.Info("stopping priority level "+level.Key, "processes", strings.Join(names, ","))
		for _, p := range procs {
			// A BACKOFF process goes to STOPPED without a signal.
			if err := p.Stop(); err != nil {
				s.logger.Error("stop failed", "process", p.Name(), "error", err)
			}
		}
		if !s.waitUntil(deadline, func() bool { return noneActive(procs) }) {
			return
		}
	}
}

// waitForShutdown waits up to shutdown_timeout for every process to stop.
func (s *Supervisor) waitForShutdown() {
	s.waitUntil(time.Now().Add(s.shutdownTimeout()), s.allStopped)
}

// waitUntil reaps children until done reports true and returns true. When
// deadline passes or a second SIGTERM, SIGINT or SIGQUIT arrives it SIGKILLs
// every remaining process and returns false.
func (s *Supervisor) waitUntil(deadline time.Time, done func() bool) bool {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	// The main loop no longer runs, so SIGCHLD must be handled here:
	// otherwise exited children stay zombies and never leave STOPPING.
	var sigC <-chan os.Signal
	if s.signals != nil {
		sigC = s.signals.C
	}

	if done() {
		return true
	}
	for {
		select {
		case <-ctx.Done():
			s.logger.Warn("shutdown timeout exceeded, killing remaining processes")
			s.killRemaining()
			return false
		case sig := <-sigC:
			switch sig {
			case syscall.SIGCHLD:
				s.handleSigchld()
				if done() {
					return true
				}
			case syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT:
				s.logger.Warn("signal received during shutdown, killing remaining processes", "signal", signalName(sig))
				s.killRemaining()
				return false
			}
		case <-ticker.C:
			// Reap on every tick too: coalesced or dropped SIGCHLDs must
			// not stall shutdown.
			s.handleSigchld()
			if done() {
				return true
			}
		}
	}
}

func noneActive(procs []*process.Process) bool {
	for _, p := range procs {
		if active(p.State()) {
			return false
		}
	}
	return true
}

// killReapGrace bounds how long killRemaining waits to reap SIGKILLed
// children. It is a var so tests can shorten it.
var killReapGrace = time.Second

// killRemaining sends SIGKILL to every process that has not stopped and
// reaps them, so no child outlives the daemon.
func (s *Supervisor) killRemaining() {
	for _, p := range s.manager.Processes() {
		if active(p.State()) {
			p.Kill()
		}
	}
	deadline := time.Now().Add(killReapGrace)
	for {
		s.handleSigchld()
		if s.allStopped() {
			return
		}
		if time.Now().After(deadline) {
			for _, p := range s.manager.Processes() {
				if active(p.State()) {
					s.logger.Error(fmt.Sprintf("process %s stuck, giving up", p.Name()))
				}
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Supervisor) allStopped() bool {
	for _, p := range s.manager.Processes() {
		if active(p.State()) {
			return false
		}
	}
	return true
}

func active(state process.State) bool {
	return state == process.Running || state == process.Starting || state == process.Stopping
}

// Shutdown triggers a graceful shutdown.
func (s *Supervisor) Shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.shutting {
		s.shutting = true
		close(s.shutdownCh)
	}
}

// Done returns a channel that closes when the supervisor has finished.
func (s *Supervisor) Done() <-chan struct{} { return s.doneCh }

// Loaded is closed once Run has loaded the programs from the config; the
// API holds requests until then (#317).
func (s *Supervisor) Loaded() <-chan struct{} { return s.loadedCh }

// IsShuttingDown returns true if the supervisor is shutting down.
func (s *Supervisor) IsShuttingDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutting
}

// Readiness reports which of the named processes, or of the autostart
// processes when names is empty, are not RUNNING (FUNC-030). STARTING and
// BACKOFF are pending: they may still come up. Any other state, FATAL
// included, is failing. The unfiltered lists are sorted by name.
func (s *Supervisor) Readiness(names []string) (pending, failing []string, err error) {
	var procs []*process.Process
	if len(names) == 0 {
		for _, p := range s.manager.Processes() {
			if cfg := p.Config(); cfg.Autostart != nil && *cfg.Autostart {
				procs = append(procs, p)
			}
		}
		sort.Slice(procs, func(i, j int) bool { return procs[i].Name() < procs[j].Name() })
	} else {
		for _, name := range names {
			p, err := s.manager.GetProcess(name)
			if err != nil {
				return nil, nil, err
			}
			procs = append(procs, p)
		}
	}
	autostarted := s.autostarted.Load()
	for _, p := range procs {
		switch st := p.State(); {
		case st == process.Running:
		case st == process.Starting, st == process.Backoff:
			pending = append(pending, p.Name())
		case st == process.Stopped && !autostarted && isAutostart(p):
			// Loaded but not started yet: the API answers between
			// LoadConfig and AutostartAll (#317).
			pending = append(pending, p.Name())
		default:
			failing = append(failing, p.Name())
		}
	}
	return pending, failing, nil
}

func isAutostart(p *process.Process) bool {
	a := p.Config().Autostart
	return a != nil && *a
}

// Version returns version info.
func (s *Supervisor) Version() map[string]string {
	return map[string]string{
		"version": version.Version,
		"commit":  version.Commit,
		"date":    version.Date,
		"pid":     fmt.Sprintf("%d", os.Getpid()),
	}
}

// PID returns the daemon PID.
func (s *Supervisor) PID() int { return os.Getpid() }

// GetConfig returns the current config.
func (s *Supervisor) GetConfig() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.config
}

// Reload re-reads config and applies changes.
func (s *Supervisor) Reload() (config.ReloadResult, error) {
	// The API caller waits for a running reload rather than being refused.
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	return s.applyReload()
}

// warnWebChange logs when a reloaded [server.web] differs from the one the
// daemon started with: the UI is not rebuilt on reload.
// applyLogChange applies a changed log_level at once and warns that a changed
// log_format or logfile needs a restart (FUNC-017).
func (s *Supervisor) applyLogChange(oldCfg, newCfg *config.Config) {
	o, n := oldCfg.Supervisor, newCfg.Supervisor
	if o.LogLevel != n.LogLevel && s.setLogLevel != nil {
		if err := s.setLogLevel(n.LogLevel); err != nil {
			s.logger.Error("cannot change log level", "error", err)
		} else {
			s.logger.Info("log level changed", "from", o.LogLevel, "to", n.LogLevel)
		}
	}
	if o.LogFormat != n.LogFormat || o.Logfile != n.Logfile {
		s.logger.Warn("supervisor.log_format and supervisor.logfile changes take effect after restart")
	}
}

// warnRestartOnly logs, for each startup-only [supervisor] setting that a
// reload changed, that it takes effect after restart (FUNC-047, 067, 068).
func (s *Supervisor) warnRestartOnly(oldCfg, newCfg *config.Config) {
	o, n := oldCfg.Supervisor, newCfg.Supervisor
	for _, c := range []struct {
		key     string
		changed bool
	}{
		{"directory", o.Directory != n.Directory},
		{"umask", o.Umask != n.Umask},
		{"minfds", o.Minfds != n.Minfds},
		{"minprocs", o.Minprocs != n.Minprocs},
		{"user", o.User != n.User},
		{"syslog_address", o.SyslogAddress != n.SyslogAddress},
	} {
		if c.changed {
			s.logger.Warn("supervisor." + c.key + " change takes effect after restart")
		}
	}
}

func (s *Supervisor) warnWebChange(newCfg *config.Config) {
	if newCfg.Server.Web != s.startupWeb {
		s.logger.Warn("server.web changes take effect after restart")
	}
	if newCfg.Server.Metrics != s.startupMetrics {
		s.logger.Warn("server.metrics change takes effect after restart")
	}
}

// signalName names sig as in <signal.h> ("SIGTERM") for log output (ADR-038).
func signalName(sig os.Signal) string {
	if s, ok := sig.(syscall.Signal); ok {
		return unix.SignalName(s)
	}
	return sig.String()
}

// webhookConfigs converts the config's webhooks for the delivery manager.
func webhookConfigs(cfg *config.Config) []events.WebhookConfig {
	out := make([]events.WebhookConfig, 0, len(cfg.Webhooks))
	for name, w := range cfg.Webhooks {
		types := make([]events.EventType, len(w.Events))
		for i, e := range w.Events {
			types[i] = events.EventType(e)
		}
		out = append(out, events.WebhookConfig{
			Name:       name,
			URL:        w.URL,
			Events:     types,
			Headers:    w.Headers,
			Timeout:    time.Duration(w.Timeout) * time.Second,
			MaxRetries: w.MaxRetries,
			Template:   w.Template,
			RoutingKey: w.RoutingKey,
		})
	}
	return out
}
