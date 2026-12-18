// Package api exposes the Kahi control API over Unix socket and optional TCP.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kahiteam/kahi/internal/config"
	"github.com/kahiteam/kahi/internal/events"
	"github.com/kahiteam/kahi/internal/sockutil"
	"golang.org/x/crypto/bcrypt"
)

// checkSocketMode verifies the bound socket without following anything; a
// seam so the fail-closed path is testable.
var checkSocketMode = verifySocketMode

// ProcessInfo describes the runtime state of a managed process.
type ProcessInfo struct {
	Name  string `json:"name"`
	Group string `json:"group"`
	// Program is the program the process belongs to: a member of a
	// [groups] table has the table as Group, so name:* resolves a group
	// first, then a program (ADR-034).
	Program     string `json:"program"`
	State       string `json:"state"`
	StateCode   int    `json:"statecode"`
	PID         int    `json:"pid"`
	Uptime      int64  `json:"uptime"`
	Description string `json:"description"`
	ExitStatus  int    `json:"exitstatus"`
	// ExitSignal names the signal that killed the process ("SIGKILL"); then
	// ExitStatus is -1 (#201).
	ExitSignal string `json:"exitsignal,omitempty"`
}

// ProcessManager provides process management operations to the API layer.
type ProcessManager interface {
	List() []ProcessInfo
	Get(name string) (ProcessInfo, error)
	Start(name string) error
	Stop(name string) error
	Restart(name string) error
	Signal(name string, sig string) error
	WriteStdin(name string, data []byte) error
	// Attach takes a running process for a kahi ctl attach session
	// (FUNC-034, ADR-044); WriteStdin refuses writes until Release.
	Attach(name string) (AttachSession, error)
	// ReadLog returns the last length bytes of a stream's in-memory buffer
	// and whether they start after the beginning of the captured output.
	ReadLog(name string, stream string, offset int64, length int) ([]byte, bool, error)
	// ReadLogFrom returns what a stream's in-memory buffer holds after
	// offset, the offset it starts at, the total captured and the stream's
	// generation, for resuming a log stream (ADR-033).
	ReadLogFrom(name, stream string, offset int64) (data []byte, start, total int64, generation string, err error)
	// SubscribeLog calls fn with each chunk captured on a stream from now on
	// and its stream id, until cancel (ADR-040). fn must not block.
	SubscribeLog(name, stream string, fn func(data []byte, id string)) (cancel func(), err error)

	// Bulk actions over every configured process, in priority order
	// (ascending for start, descending for stop). Each returns one result per
	// process acted on, never nil.
	StartAllOrdered() []ActionResult
	StopAllOrdered() []ActionResult
	RestartAllOrdered() []ActionResult
	// ShuttingDown reports whether process shutdown has begun.
	ShuttingDown() bool
}

// AttachSession is a held attach session.
type AttachSession interface {
	Write(data []byte) error
	Release()
}

// ActionResult statuses.
const (
	ActionOK      = "ok"
	ActionSkipped = "skipped"
	ActionError   = "error"
)

// ActionResult is the outcome of a bulk action for one process. Error is set
// only when Status is ActionError.
type ActionResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// GroupManager provides group-level operations.
type GroupManager interface {
	ListGroups() []string
	StartGroup(name string) error
	StopGroup(name string) error
	RestartGroup(name string) error
}

// ConfigManager provides config management operations.
type ConfigManager interface {
	GetConfig() any
	Reload() (config.ReloadResult, error)
	PreviewReload() (config.ReloadResult, error)
	// AddGroup activates a group the loaded config defines that was removed
	// at runtime; RemoveGroup removes a group whose processes are stopped
	// (FUNC-011, ADR-034).
	AddGroup(name string) error
	RemoveGroup(name string, stop bool) error
	// ReloadGroups and PreviewReloadGroups limit a reload to the named
	// groups; Avail lists the programs and pools of the config file
	// (FUNC-085, ADR-051).
	ReloadGroups(groups []string) (config.ReloadResult, error)
	PreviewReloadGroups(groups []string) (config.ReloadResult, error)
	Avail() ([]config.AvailEntry, error)
}

// DaemonInfo describes the running daemon.
type DaemonInfo interface {
	IsShuttingDown() bool
	// Readiness reports which of the named processes, or of the autostart
	// processes when names is empty, are not RUNNING: pending while STARTING
	// or in BACKOFF, failing in any other state (FUNC-030).
	Readiness(names []string) (pending, failing []string, err error)
	Version() map[string]string
	PID() int
	Shutdown()
}

// Server is the HTTP API server for Kahi.
type Server struct {
	processes  ProcessManager
	groups     GroupManager
	config     ConfigManager
	daemon     DaemonInfo
	bus        *events.Bus
	logger     *slog.Logger
	mux        *http.ServeMux
	handler    http.Handler // s.mux behind cross-origin protection; what both servers serve
	unixLn     net.Listener
	tcpLn      net.Listener
	unixServer *http.Server
	tcpServer  *http.Server
	ui         http.Handler // Web UI under /ui/; nil when disabled
	attach     attachConns  // hijacked kahi ctl attach sessions
	metricsOn  bool         // [server.metrics] enabled
	metrics    http.Handler // /metrics; nil when metrics are off or unavailable

	// bulkMu allows one bulk action at a time across both listeners.
	bulkMu sync.Mutex

	authUser string
	authPass string // bcrypt hash

	loaded   <-chan struct{} // closed once the config is loaded; nil: no wait
	stopping chan struct{}   // closed by Stop, releasing requests still waiting
	stopOnce sync.Once
}

// Config holds API server configuration.
type Config struct {
	UnixSocket string
	SocketMode os.FileMode
	TCPAddr    string
	TCPEnabled bool
	Username   string
	Password   string // bcrypt hash

	// UI serves the Web UI under /ui/ behind requireAuth; nil disables it.
	UI http.Handler

	// MetricsEnabled mounts /metrics behind requireAuth (FUNC-060). Metrics
	// serves it; nil with MetricsEnabled means the collector could not be
	// built and /metrics answers 503.
	MetricsEnabled bool
	Metrics        http.Handler

	// Loaded is closed once the supervisor has loaded the programs from its
	// config. Until then every request waits (see waitLoaded); nil means
	// there is nothing to wait for (#317).
	Loaded <-chan struct{}
}

// NewServer creates an API server with the given dependencies.
func NewServer(cfg Config, pm ProcessManager, gm GroupManager, cm ConfigManager, di DaemonInfo, bus *events.Bus, logger *slog.Logger) *Server {
	s := &Server{
		processes: pm,
		groups:    gm,
		config:    cm,
		daemon:    di,
		bus:       bus,
		logger:    logger,
		ui:        cfg.UI,
		metricsOn: cfg.MetricsEnabled,
		metrics:   cfg.Metrics,
		authUser:  cfg.Username,
		authPass:  cfg.Password,
		loaded:    cfg.Loaded,
		stopping:  make(chan struct{}),
	}
	s.mux = s.buildMux()
	s.handler = protectCrossOrigin(s.waitLoaded(jsonMuxErrors(s.mux)))
	return s
}

// startupWait caps how long a request waits for the supervisor to load its
// config; a variable so tests can shorten it.
var startupWait = 10 * time.Second

// waitLoaded holds every request until the supervisor has loaded the
// programs from its config. The listeners are bound as root before the
// privilege drop and the config is loaded after it, so without this a
// request in between found no programs: "no such process", /healthz "ok",
// /readyz "ready" (#317, ADR-055). In practice the wait is milliseconds;
// after startupWait the request gets 503 STARTING. Stop releases waiting
// requests. The ResponseWriter is passed on unwrapped, so SSE flushing and
// the attach hijack keep working.
func (s *Server) waitLoaded(next http.Handler) http.Handler {
	if s.loaded == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-s.loaded:
			next.ServeHTTP(w, r)
			return
		default:
		}
		timer := time.NewTimer(startupWait)
		defer timer.Stop()
		select {
		case <-s.loaded:
			next.ServeHTTP(w, r)
		case <-timer.C:
			writeError(w, http.StatusServiceUnavailable, "daemon is starting", "STARTING")
		case <-s.stopping:
			writeError(w, http.StatusServiceUnavailable, "daemon is starting", "STARTING")
		case <-r.Context().Done():
		}
	})
}

// protectCrossOrigin wraps the route table so a browser cannot be made to send
// state-changing requests on behalf of another site.
//
// SEC-025 / ADR-028: the API authenticates with HTTP Basic credentials, which a
// browser caches per origin and attaches to cross-site requests. Process and
// group actions, config reload and shutdown read no body, and signal and stdin
// decode JSON without a Content-Type check, so without this a cross-site HTML
// form could drive any of them, up to shutting the daemon down. The standard
// library check rejects unsafe-method requests whose Sec-Fetch-Site is anything
// but same-origin or none, or, lacking that header, whose Origin host[:port]
// differs from Host. Requests with neither header (kahi ctl, curl, scripts) are
// allowed. GET, HEAD and OPTIONS always pass, so no safe-method handler may
// change state.
//
// It wraps the whole mux, so it runs before requireAuth: a cross-site request
// is refused the same way whatever its credentials.
func protectCrossOrigin(next http.Handler) http.Handler {
	csrf := http.NewCrossOriginProtection()
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected", errorCode(http.StatusForbidden))
	}))
	return csrf.Handler(next)
}

// jsonMuxErrors serves the mux's own 404 and 405 under /api/ as the API's
// JSON errors, so every API error has one shape (FUNC-026). The 405 keeps its
// Allow header. Paths outside /api/ keep the mux's plain responses.
func jsonMuxErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" || !strings.HasPrefix(r.URL.Path, "/api/") {
			mux.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{header: http.Header{}, status: http.StatusNotFound}
		h.ServeHTTP(rec, r)
		if allow := rec.header.Get("Allow"); allow != "" {
			w.Header().Set("Allow", allow)
		}
		msg := "not found"
		if rec.status == http.StatusMethodNotAllowed {
			msg = "method not allowed"
		}
		writeError(w, rec.status, msg, errorCode(rec.status))
	})
}

// statusRecorder keeps the status and headers a handler writes and discards
// its body.
type statusRecorder struct {
	header http.Header
	status int
}

func (r *statusRecorder) Header() http.Header         { return r.header }
func (r *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusRecorder) WriteHeader(status int)      { r.status = status }

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()

	// Probe endpoints -- no auth required.
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)

	// API v1 endpoints -- auth required on TCP.
	mux.HandleFunc("GET /api/v1/processes", s.requireAuth(s.handleListProcesses))
	mux.HandleFunc("GET /api/v1/processes/{name}", s.requireAuth(s.handleGetProcess))
	mux.HandleFunc("POST /api/v1/processes/{name}/start", s.requireAuth(s.handleStartProcess))
	mux.HandleFunc("POST /api/v1/processes/{name}/stop", s.requireAuth(s.handleStopProcess))
	mux.HandleFunc("POST /api/v1/processes/{name}/restart", s.requireAuth(s.handleRestartProcess))
	mux.HandleFunc("POST /api/v1/processes/{name}/signal", s.requireAuth(s.handleSignalProcess))
	mux.HandleFunc("POST /api/v1/processes/{name}/stdin", s.requireAuth(s.handleWriteStdin))
	mux.HandleFunc("POST /api/v1/processes/{name}/attach", s.requireAuth(s.handleAttach))
	mux.HandleFunc("GET /api/v1/processes/{name}/log/{stream}", s.requireAuth(s.handleReadLog))
	mux.HandleFunc("GET /api/v1/processes/{name}/log/{stream}/stream", s.requireAuth(s.handleStreamLog))

	mux.HandleFunc("GET /api/v1/groups", s.requireAuth(s.handleListGroups))
	mux.HandleFunc("POST /api/v1/groups/{name}/start", s.requireAuth(s.handleStartGroup))
	mux.HandleFunc("POST /api/v1/groups/{name}/stop", s.requireAuth(s.handleStopGroup))
	mux.HandleFunc("POST /api/v1/groups/{name}/restart", s.requireAuth(s.handleRestartGroup))
	mux.HandleFunc("POST /api/v1/groups/{name}/add", s.requireAuth(s.handleGroupChange(true)))
	mux.HandleFunc("POST /api/v1/groups/{name}/remove", s.requireAuth(s.handleGroupChange(false)))

	mux.HandleFunc("GET /api/v1/config", s.requireAuth(s.handleGetConfig))
	mux.HandleFunc("POST /api/v1/config/reload", s.requireAuth(s.handleReloadConfig))
	mux.HandleFunc("GET /api/v1/config/avail", s.requireAuth(s.handleAvail))

	mux.HandleFunc("POST /api/v1/shutdown", s.requireAuth(s.handleShutdown))
	mux.HandleFunc("GET /api/v1/version", s.requireAuth(s.handleVersion))

	mux.HandleFunc("GET /api/v1/events/stream", s.requireAuth(s.handleEventStream))

	// Bulk actions (FUNC-083). POST only, so no safe-method route changes state.
	mux.HandleFunc("POST /api/v1/all/start", s.requireAuth(s.handleBulk(func() []ActionResult { return s.processes.StartAllOrdered() })))
	mux.HandleFunc("POST /api/v1/all/stop", s.requireAuth(s.handleBulk(func() []ActionResult { return s.processes.StopAllOrdered() })))
	mux.HandleFunc("POST /api/v1/all/restart", s.requireAuth(s.handleBulk(func() []ActionResult { return s.processes.RestartAllOrdered() })))

	// Prometheus metrics (FUNC-060, ADR-049): outside /api/v1, behind the
	// same auth (TCP only) and cross-origin protection.
	mux.HandleFunc("GET /metrics", s.requireAuth(s.handleMetrics))

	// Web UI (FUNC-084, ADR-029): one authenticated subtree, so a UI route
	// cannot be registered without authentication.
	if s.ui != nil {
		mux.HandleFunc("GET /ui/", s.requireAuth(s.ui.ServeHTTP))
		mux.HandleFunc("GET /{$}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ui/", http.StatusFound)
		}))
	}

	return mux
}

// Start begins serving on the configured listeners.
func (s *Server) Start() error {
	return s.StartWithContext(context.Background())
}

// StartWithContext begins serving on the configured listeners with a context.
func (s *Server) StartWithContext(ctx context.Context) error {
	// This is a no-op; listeners are started via StartUnix/StartTCP.
	_ = ctx
	return nil
}

// StartUnix creates and begins serving on a Unix domain socket.
func (s *Server) StartUnix(path string, mode os.FileMode) error {
	// Remove stale socket from previous run.
	if err := removeStaleSocket(path); err != nil {
		return fmt.Errorf("cannot create socket: %s: %w", path, err)
	}

	// SEC-023: bind under a umask that yields the configured mode, so the
	// socket is owner-only from the moment it exists. Unix-socket peers skip
	// authentication, so a connection accepted before a later chmod would be
	// a full control session. There is no chmod by path: as root, in a socket
	// directory the drop user owns since an earlier run, it followed a
	// symlink swapped in after the bind (decided 2026-11-20).
	ln, err := sockutil.ListenUnix(path, mode)
	if err != nil {
		return fmt.Errorf("cannot create socket: %s: %w", path, err)
	}

	// SEC-022 fails closed: a socket that did not come out as configured
	// (a default ACL on the directory, a platform without umask semantics)
	// is never served.
	if err := checkSocketMode(path, mode); err != nil {
		_ = ln.Close()
		return fmt.Errorf("cannot set socket permissions: %s: %w", path, err)
	}

	s.unixLn = ln
	s.unixServer = s.newHTTPServer()

	go func() {
		if err := s.unixServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Error("unix server error", "error", err)
		}
	}()

	s.logger.Info("unix socket server started", "path", path)
	return nil
}

// readHeaderTimeout bounds how long a client may take to send request
// headers, which are read before authentication. It is a var so tests can
// shorten it.
var readHeaderTimeout = 10 * time.Second

// refuseUnauthenticated makes a 401 end the connection at once: Go would
// otherwise read and discard up to 256 KB of an unread request body, with
// no deadline, before closing, so a client without credentials could hold
// the connection by trickling its body.
func refuseUnauthenticated(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
}

// newHTTPServer returns the server used for both listeners. The header
// read is bounded, and so is the wait for the next request on a kept-alive
// connection (without it, Go waits forever, so a client could hold
// connections after /healthz or a 401 until the daemon ran out of file
// descriptors). ReadTimeout and WriteTimeout would cut off the long-lived
// SSE streams and attach sessions; IdleTimeout applies only between
// requests.
func (s *Server) newHTTPServer() *http.Server {
	return &http.Server{Handler: s.handler, ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout}
}

// idleTimeout is how long a kept-alive connection may wait for its next
// request; a variable so tests can shorten it.
var idleTimeout = 120 * time.Second

// StartTCP begins serving on a TCP address.
func (s *Server) StartTCP(addr string) error {
	// Fail-closed TCP authentication (SEC-015): refuse to open the listener
	// without credentials for any bind address, loopback included. This is a
	// defense-in-depth guard mirroring the config-validation gate; the Unix
	// socket remains the password-free local path.
	if s.authUser == "" || s.authPass == "" {
		return fmt.Errorf("http listener on %s requires username/password", addr)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("cannot bind %s: %w", addr, err)
	}

	s.tcpLn = ln
	s.tcpServer = s.newHTTPServer()

	// Warn about binding to all interfaces.
	host, _, _ := net.SplitHostPort(addr)
	if host == "0.0.0.0" || host == "" || host == "::" {
		s.logger.Warn("HTTP server bound to all interfaces", "addr", addr)
	}

	go func() {
		if err := s.tcpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			s.logger.Error("tcp server error", "error", err)
		}
	}()

	s.logger.Info("tcp http server started", "addr", addr)
	return nil
}

// Stop gracefully shuts down all listeners. Shutdown waits for active
// handlers, and an SSE stream only ends when its client goes away, so once ctx
// expires the remaining connections are closed.
func (s *Server) Stop(ctx context.Context) error {
	// A request still waiting for the config (startup failed after the
	// bind) is answered now instead of holding Shutdown.
	s.stopOnce.Do(func() { close(s.stopping) })
	// Hijacked attach connections are no longer the servers' to close.
	s.attach.closeAll()
	var errs []error
	for _, srv := range []*http.Server{s.unixServer, s.tcpServer} {
		if srv == nil {
			continue
		}
		if err := srv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
			if ctx.Err() != nil {
				if cerr := srv.Close(); cerr != nil {
					errs = append(errs, cerr)
				}
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("server shutdown errors: %v", errs)
	}
	return nil
}

// UnixAddr returns the address of the Unix listener, or empty if not started.
func (s *Server) UnixAddr() string {
	if s.unixLn != nil {
		return s.unixLn.Addr().String()
	}
	return ""
}

// TCPAddr returns the address of the TCP listener, or empty if not started.
func (s *Server) TCPAddr() string {
	if s.tcpLn != nil {
		return s.tcpLn.Addr().String()
	}
	return ""
}

// verifySocketMode reports an error unless path is a socket (not followed)
// whose permission bits are exactly mode's owner bits.
func verifySocketMode(path string, mode os.FileMode) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s is not the bound socket", path)
	}
	if want := mode.Perm() &^ 0o077; fi.Mode().Perm() != want {
		return fmt.Errorf("mode %#o after bind, want %#o", fi.Mode().Perm(), want)
	}
	return nil
}

func removeStaleSocket(path string) error {
	// Lstat: a symlink at the socket path is not a socket, and is refused
	// rather than judged by its target.
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket", path)
	}
	// A socket that accepts a connection belongs to a running daemon.
	// Removing it would take over that daemon's control socket and leave it
	// supervising processes nobody can reach.
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close()
		return fmt.Errorf("another kahi daemon is running on %s", path)
	}
	return os.Remove(path)
}

// ProbeSocket reports what StartUnix would find at path, without removing
// or binding anything (FUNC-087): running is true when a daemon accepts
// connections there, err is the error StartUnix would fail with for a path
// that is not a socket.
func ProbeSocket(path string) (running bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot create socket: %s: %w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return false, fmt.Errorf("cannot create socket: %s: %w", path, fmt.Errorf("%s exists and is not a socket", path))
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = conn.Close()
		return true, nil
	}
	return false, nil
}

// --- HTTP Handlers ---

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if s.daemon != nil && s.daemon.IsShuttingDown() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "shutting_down",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.daemon == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
		return
	}
	var names []string
	if filter := r.URL.Query().Get("process"); filter != "" {
		names = strings.Split(filter, ",")
	}
	pending, failing, err := s.daemon.Readiness(names)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "BAD_REQUEST")
		return
	}
	if len(pending) > 0 || len(failing) > 0 {
		// Both lists are always present, so a probe log shows what blocks.
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "not_ready",
			"pending": append([]string{}, pending...),
			"failing": append([]string{}, failing...),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleListProcesses(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.processes.List())
}

func (s *Server) handleGetProcess(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	info, err := s.processes.Get(name)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error(), "NOT_FOUND")
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// refuseDuringShutdown answers 409 SHUTTING_DOWN once the daemon is
// shutting down: start, restart and bulk actions start nothing then
// (FUNC-038).
func (s *Server) refuseDuringShutdown(w http.ResponseWriter) bool {
	if s.daemon != nil && s.daemon.IsShuttingDown() {
		writeError(w, http.StatusConflict, "daemon is shutting down", "SHUTTING_DOWN")
		return true
	}
	return false
}

// writeStartError maps a start or restart error; the manager refuses with
// "daemon is shutting down" once process shutdown has begun.
func writeStartError(w http.ResponseWriter, err error) {
	if err.Error() == "daemon is shutting down" {
		writeError(w, http.StatusConflict, err.Error(), "SHUTTING_DOWN")
		return
	}
	statusCode := classifyError(err)
	writeError(w, statusCode, err.Error(), errorCode(statusCode))
}

func (s *Server) handleStartProcess(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.refuseDuringShutdown(w) {
		return
	}
	if err := s.processes.Start(name); err != nil {
		writeStartError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "started", "name": name})
}

func (s *Server) handleStopProcess(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.processes.Stop(name); err != nil {
		statusCode := classifyError(err)
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped", "name": name})
}

func (s *Server) handleRestartProcess(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.refuseDuringShutdown(w) {
		return
	}
	if err := s.processes.Restart(name); err != nil {
		writeStartError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "restarted", "name": name})
}

// maxSignalBody bounds the JSON body of a signal request, {"signal":"NAME"}
// (#322).
const maxSignalBody = 4 << 10

func (s *Server) handleSignalProcess(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Signal string `json:"signal"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSignalBody)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Signal == "" {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("signal request body exceeds %d bytes", maxSignalBody), "TOO_LARGE")
			return
		}
		writeError(w, http.StatusBadRequest, "request body must contain {\"signal\":\"NAME\"}", "BAD_REQUEST")
		return
	}
	if err := s.processes.Signal(name, body.Signal); err != nil {
		statusCode := classifyError(err)
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	// Signal names follow <signal.h> in every output (ADR-038).
	_, canonical, _ := config.ParseSignal(body.Signal)
	writeJSON(w, http.StatusOK, map[string]string{"status": "signaled", "name": name, "signal": canonical})
}

// maxStdinData bounds one stdin write through the API, as maxAttachFrame
// bounds an attach input frame (FUNC-077).
const maxStdinData = 1 << 20

func (s *Server) handleWriteStdin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Data string `json:"data"`
	}
	// The JSON envelope of at most maxStdinData bytes of data (FUNC-077).
	r.Body = http.MaxBytesReader(w, r.Body, 2*maxStdinData)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("stdin data exceeds %d bytes", maxStdinData), "TOO_LARGE")
			return
		}
		writeError(w, http.StatusBadRequest, "request body must contain {\"data\":\"...\"}", "BAD_REQUEST")
		return
	}
	if len(body.Data) > maxStdinData {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("stdin data exceeds %d bytes", maxStdinData), "TOO_LARGE")
		return
	}
	if err := s.processes.WriteStdin(name, []byte(body.Data)); err != nil {
		statusCode := classifyError(err)
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "written", "name": name})
}

func (s *Server) handleReadLog(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	stream := r.PathValue("stream")
	if stream != "stdout" && stream != "stderr" {
		writeError(w, http.StatusBadRequest, "stream must be stdout or stderr", "BAD_REQUEST")
		return
	}

	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	const maxReadLength = 16777216 // 16MB, the largest capture buffer (FUNC-086, ADR-048)
	length := 1600
	if l := r.URL.Query().Get("length"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 {
			if v > maxReadLength {
				writeError(w, http.StatusBadRequest, "length exceeds maximum of 16777216", "BAD_REQUEST")
				return
			}
			length = v
		}
	}

	data, truncated, err := s.processes.ReadLog(name, stream, offset, length)
	if err != nil {
		statusCode := classifyError(err)
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	// The first line may be cut: the Web UI drops it (FUNC-079).
	if truncated {
		w.Header().Set("X-Kahi-Log-Truncated", "true")
	}
	_, _ = w.Write(data)
}

// handleBulk runs one bulk action (FUNC-083). The shutdown check comes before
// the lock, so SHUTTING_DOWN wins over CONFLICT. The supervisor's flag covers
// API-triggered shutdown; the manager's covers signal-driven shutdown, where
// the supervisor's flag is never set. The action ignores the request context,
// so a client disconnect does not abort it.
func (s *Server) handleBulk(action func() []ActionResult) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if (s.daemon != nil && s.daemon.IsShuttingDown()) || s.processes.ShuttingDown() {
			writeError(w, http.StatusConflict, "daemon is shutting down", "SHUTTING_DOWN")
			return
		}
		if !s.bulkMu.TryLock() {
			writeError(w, http.StatusConflict, "bulk action in progress", errorCode(http.StatusConflict))
			return
		}
		defer s.bulkMu.Unlock()

		results := action()
		if results == nil {
			results = []ActionResult{}
		}
		writeJSON(w, http.StatusOK, map[string][]ActionResult{"results": results})
	}
}

func (s *Server) handleStreamLog(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	stream := r.PathValue("stream")
	if stream != "stdout" && stream != "stderr" {
		writeError(w, http.StatusBadRequest, "stream must be stdout or stderr", "BAD_REQUEST")
		return
	}

	// Verify process exists.
	if _, err := s.processes.Get(name); err != nil {
		writeError(w, http.StatusNotFound, err.Error(), "NOT_FOUND")
		return
	}

	// Last-Event-ID "{generation}-{offset}" resumes after that offset; absent
	// or empty, the stream carries live output only (FUNC-027, ADR-033).
	resume := r.Header.Get("Last-Event-ID")
	var resumeGen string
	var resumeOffset int64
	if resume != "" {
		var ok bool
		resumeGen, resumeOffset, ok = parseStreamID(resume)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid resume position: "+resume, "BAD_REQUEST")
			return
		}
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported", "SERVER_ERROR")
		return
	}

	// Subscribe before flushing the headers and before reading the replay: a
	// client that reads its backlog once the stream is open (the Web UI log
	// viewer) then cannot miss a chunk published in between. A channel
	// serializes writes to the response. A client that falls 64 chunks
	// behind has its stream closed rather than chunks dropped: it reconnects
	// with its last id and the replay delivers them.
	type logChunk struct{ id, data string }
	ch := make(chan logChunk, 64)
	overflow := make(chan struct{})
	var overflowOnce sync.Once
	// The stream is fed by the capture writer, not the event bus (ADR-040),
	// so it works whether or not the program enables log events.
	cancel, err := s.processes.SubscribeLog(name, stream, func(data []byte, id string) {
		select {
		case ch <- logChunk{id: id, data: string(data)}:
		default:
			overflowOnce.Do(func() { close(overflow) })
		}
	})
	if err != nil {
		statusCode := classifyError(err)
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	replayedGen, replayedEnd := "", int64(-1)
	if resume != "" {
		data, start, total, gen, err := s.processes.ReadLogFrom(name, stream, resumeOffset)
		if err != nil {
			return
		}
		switch {
		case gen != resumeGen || resumeOffset > total:
			// The process was created again; offsets restarted at 0.
			_, _ = fmt.Fprint(w, "event: reset\ndata: {}\n\n")
			data, start, _, _, _ = s.processes.ReadLogFrom(name, stream, 0)
		case start > resumeOffset:
			_, _ = fmt.Fprintf(w, "event: gap\ndata: {\"bytes\": %d}\n\n", start-resumeOffset)
		}
		replayedGen, replayedEnd = gen, start+int64(len(data))
		if len(data) > 0 {
			writeSSELog(w, gen+"-"+strconv.FormatInt(replayedEnd, 10), string(data))
		}
	}
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-overflow:
			return
		case c := <-ch:
			// Skip what the replay already sent.
			if gen, end, ok := parseStreamID(c.id); ok && gen == replayedGen && end <= replayedEnd {
				continue
			}
			writeSSELog(w, c.id, c.data)
			flusher.Flush()
		}
	}
}

// parseStreamID splits a log stream id "{generation}-{offset}".
func parseStreamID(id string) (generation string, offset int64, ok bool) {
	gen, off, found := strings.Cut(id, "-")
	n, err := strconv.ParseInt(off, 10, 64)
	if !found || gen == "" || err != nil || n < 0 {
		return "", 0, false
	}
	return gen, n, true
}

// writeSSELog writes one log event: its id, then its data (writeSSEData).
func writeSSELog(w io.Writer, id, data string) {
	if id != "" {
		_, _ = fmt.Fprintf(w, "id: %s\n", id)
	}
	writeSSEData(w, data)
}

// writeSSEData writes data as one SSE "data:" field per line, ended by a single
// blank line. Emitting each line separately means embedded newlines or
// "event:"/"data:" prefixes in (untrusted) process output are carried as literal
// data and cannot inject additional SSE frames. See SEC-013. SSE also ends a
// line at CR or CRLF, so both are normalized to LF first.
var sseLineEnds = strings.NewReplacer("\r\n", "\n", "\r", "\n")

func writeSSEData(w io.Writer, data string) {
	data = sseLineEnds.Replace(data)
	for line := range strings.SplitSeq(data, "\n") {
		_, _ = fmt.Fprintf(w, "data: %s\n", line)
	}
	_, _ = fmt.Fprint(w, "\n")
}

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.groups.ListGroups())
}

// handleGroupChange adds or removes a group (FUNC-011): 404 for a name that
// is not a group of the loaded config, 409 when the group is already active
// or still has running processes, 409 SHUTTING_DOWN during shutdown.
func (s *Server) handleGroupChange(add bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if s.daemon != nil && s.daemon.IsShuttingDown() {
			writeError(w, http.StatusConflict, "daemon is shutting down", "SHUTTING_DOWN")
			return
		}
		// ?stop=true stops the group's processes before removing it.
		stop := r.URL.Query().Get("stop") == "true"
		change := func(name string) error { return s.config.RemoveGroup(name, stop) }
		status := "removed"
		if add {
			change, status = s.config.AddGroup, "added"
		}
		if err := change(name); err != nil {
			if strings.Contains(err.Error(), "shutting down") {
				writeError(w, http.StatusConflict, err.Error(), "SHUTTING_DOWN")
				return
			}
			statusCode := classifyError(err)
			writeError(w, statusCode, err.Error(), errorCode(statusCode))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": status, "group": name})
	}
}

func (s *Server) handleStartGroup(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.refuseDuringShutdown(w) {
		return
	}
	if err := s.groups.StartGroup(name); err != nil {
		writeStartError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "started", "group": name})
}

func (s *Server) handleStopGroup(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.groups.StopGroup(name); err != nil {
		statusCode := classifyError(err)
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped", "group": name})
}

func (s *Server) handleRestartGroup(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.refuseDuringShutdown(w) {
		return
	}
	if err := s.groups.RestartGroup(name); err != nil {
		writeStartError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "restarted", "group": name})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, sanitizeConfigView(s.config.GetConfig()))
}

// sanitizeConfigView redacts secrets from any config-returning response. When
// the value is a *config.Config it is replaced by the sanitized view (masked
// environment and webhook header values, stripped webhook URL userinfo, and
// json-excluded credentials); other values pass through unchanged.
func sanitizeConfigView(v any) any {
	if c, ok := v.(*config.Config); ok {
		return config.Sanitized(c)
	}
	return v
}

func (s *Server) handleReloadConfig(w http.ResponseWriter, r *http.Request) {
	// dry_run=true reports the diff without applying it (ctl reread).
	preview := r.URL.Query().Get("dry_run") == "true"
	reload, status := s.config.Reload, "reloaded"
	if preview {
		reload, status = s.config.PreviewReload, "preview"
	}
	// groups=a,b limits the reload to those groups (FUNC-085).
	var groups []string
	for g := range strings.SplitSeq(r.URL.Query().Get("groups"), ",") {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}
	if len(groups) > 0 {
		apply := s.config.ReloadGroups
		if preview {
			apply = s.config.PreviewReloadGroups
		}
		reload = func() (config.ReloadResult, error) { return apply(groups) }
	}
	res, err := reload()
	if err != nil {
		// A config the daemon refuses is the request's problem, not the
		// server's (FUNC-035).
		statusCode := http.StatusInternalServerError
		switch {
		case strings.HasPrefix(err.Error(), "config error:"):
			statusCode = http.StatusBadRequest
		case strings.Contains(err.Error(), "shutting down"):
			writeError(w, http.StatusConflict, err.Error(), "SHUTTING_DOWN")
			return
		case strings.Contains(err.Error(), "no such group"), strings.Contains(err.Error(), "; use "):
			// The name is an argument of an existing resource, not part
			// of the URL, so 400; the code tells it from other 400s.
			writeError(w, http.StatusBadRequest, err.Error(), "UNKNOWN_GROUP")
			return
		}
		writeError(w, statusCode, err.Error(), errorCode(statusCode))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   status,
		"added":    res.Added,
		"changed":  res.Changed,
		"removed":  res.Removed,
		"warnings": res.Warnings,
	})
}

// handleAvail lists the programs and pools of the config file the daemon
// would load on reload, for kahi ctl avail (FUNC-085).
func (s *Server) handleAvail(w http.ResponseWriter, r *http.Request) {
	entries, err := s.config.Avail()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), errorCode(http.StatusBadRequest))
		return
	}
	if entries == nil {
		entries = []config.AvailEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "shutting_down"})
	go func() {
		time.Sleep(100 * time.Millisecond)
		s.daemon.Shutdown()
	}()
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.daemon.Version())
}

func (s *Server) handleEventStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported", "SERVER_ERROR")
		return
	}

	// Parse type filter.
	typesParam := r.URL.Query().Get("types")
	var typeFilter map[events.EventType]bool
	if typesParam != "" {
		typeFilter = make(map[events.EventType]bool)
		for t := range strings.SplitSeq(typesParam, ",") {
			typeFilter[events.EventType(strings.TrimSpace(t))] = true
		}
	}

	// Subscribe to all process state events + supervisor events.
	allTypes := []events.EventType{
		events.ProcessStateStopped, events.ProcessStateStarting,
		events.ProcessStateRunning, events.ProcessStateBackoff,
		events.ProcessStateStopping, events.ProcessStateExited,
		events.ProcessStateFatal,
		events.SupervisorStateRunning, events.SupervisorStateStopping,
		events.ProcessGroupAdded, events.ProcessGroupRemoved,
	}
	// Ticks and log events come only when asked for by name, so the default
	// stream stays quiet (FUNC-054, #147; FUNC-051).
	if typeFilter != nil {
		allTypes = append(allTypes, events.Tick5, events.Tick60, events.Tick3600,
			events.ProcessLogStdout, events.ProcessLogStderr)
	}

	// One subscription for every type keeps the publish order (ADR-041).
	// Its bounded queue drops the oldest event when the client falls behind;
	// the handler hands each event to this goroutine, which writes the
	// response, and gives up when the subscription or the request ends.
	type sseEvent struct {
		eventType string
		data      []byte
	}
	ch := make(chan sseEvent)
	var want []events.EventType
	for _, et := range allTypes {
		if typeFilter == nil || typeFilter[et] {
			want = append(want, et)
		}
	}
	quit := make(chan struct{})
	id := s.bus.SubscribeQueue("events stream", want, 64, func(e events.Event) {
		data, _ := json.Marshal(e.Data)
		select {
		case ch <- sseEvent{eventType: string(e.Type), data: data}:
		case <-quit:
		}
	}, func(dropped int) {
		s.logger.Warn(fmt.Sprintf("events stream queue full, dropped %d events", dropped))
	})
	// Deferred in this order, quit closes first, so a handler blocked on ch
	// returns before Unsubscribe waits for it.
	defer s.bus.Unsubscribe(id)
	defer close(quit)

	// Headers go out only after subscribing, so an event published once the
	// client sees the stream open is delivered (FUNC-078 refreshes on open).
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.eventType, ev.data)
			flusher.Flush()
		}
	}
}

// --- Auth middleware ---

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Unix socket connections skip auth.
		if isUnixConn(r) {
			next(w, r)
			return
		}

		// TCP connections require auth if configured.
		if s.authUser == "" {
			next(w, r)
			return
		}

		user, pass, ok := r.BasicAuth()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="kahi"`)
			refuseUnauthenticated(w)
			writeError(w, http.StatusUnauthorized, "authentication required", "UNAUTHORIZED")
			return
		}

		// Evaluate both comparisons unconditionally so timing does not
		// distinguish a wrong username from a wrong password.
		userOK := subtle.ConstantTimeCompare([]byte(user), []byte(s.authUser)) == 1
		passOK := checkPassword(pass, s.authPass)
		if !userOK || !passOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="kahi"`)
			refuseUnauthenticated(w)
			writeError(w, http.StatusUnauthorized, "invalid credentials", "UNAUTHORIZED")
			return
		}

		next(w, r)
	}
}

func isUnixConn(r *http.Request) bool {
	// When served over Unix socket, RemoteAddr is typically empty or "@".
	return r.RemoteAddr == "" || r.RemoteAddr == "@"
}

// checkPassword reports whether plain matches the configured bcrypt hash.
// Config validation guarantees hash is a bcrypt hash ($2 prefix); a non-bcrypt
// hash reaching here fails closed via bcrypt.CompareHashAndPassword. bcrypt's
// compare is constant-time with respect to the password.
func checkPassword(plain, hash string) bool {
	if hash == "" {
		return plain == ""
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}

// --- JSON helpers ---

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, message, code string) {
	writeJSON(w, status, map[string]string{
		"error": message,
		"code":  code,
	})
}

func classifyError(err error) int {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no such process"),
		strings.Contains(msg, "no such group"),
		strings.Contains(msg, "; use "):
		return http.StatusNotFound
	case strings.Contains(msg, "already started"),
		strings.Contains(msg, "already running"),
		strings.Contains(msg, "already active"),
		strings.Contains(msg, "has running processes"),
		strings.Contains(msg, "is still active"),
		strings.Contains(msg, "did not stop"),
		strings.Contains(msg, "stdin pipe broken"),
		strings.Contains(msg, ": stdin is full"),
		strings.Contains(msg, ": already attached"),
		strings.HasSuffix(msg, ": attached"):
		return http.StatusConflict
	case strings.Contains(msg, "invalid signal"),
		strings.Contains(msg, "not running"),
		strings.Contains(msg, "does not accept stdin"),
		strings.Contains(msg, "stdin carries the event listener protocol"):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func errorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "BAD_REQUEST"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "CONFLICT"
	case http.StatusUnauthorized:
		return "UNAUTHORIZED"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusMethodNotAllowed:
		return "METHOD_NOT_ALLOWED"
	default:
		return "SERVER_ERROR"
	}
}

// handleMetrics serves /metrics, or says why it cannot (FUNC-060).
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	switch {
	case !s.metricsOn:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "metrics not enabled"})
	case s.metrics == nil:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "metrics unavailable"})
	default:
		s.metrics.ServeHTTP(w, r)
	}
}
