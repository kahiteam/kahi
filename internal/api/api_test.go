package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kahiteam/kahi/internal/config"
	"github.com/kahiteam/kahi/internal/events"
	"golang.org/x/crypto/bcrypt"
)

// testPassHash is a bcrypt hash of "secret" used by auth tests; the plaintext
// password fallback was removed, so helpers must configure a real bcrypt hash.
var testPassHash = mustHash("secret")

func mustHash(pw string) string {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		panic(err)
	}
	return string(h)
}

// --- Mock implementations ---

type mockProcessManager struct {
	processes []ProcessInfo
	// logHeld, logTotal and logGen describe the stdout buffer ReadLogFrom
	// serves (ADR-033).
	logHeld  []byte
	logTotal int64
	logGen   string
	// logTruncated is what ReadLog reports for its data.
	logTruncated bool

	// Log stream subscribers (ADR-040), fed by feedLog.
	logMu   sync.Mutex
	logFns  map[int]func(data []byte, id string)
	logNext int

	attach *mockSession // nil: Attach answers "not running"
}

func (m *mockProcessManager) SubscribeLog(name, stream string, fn func(data []byte, id string)) (func(), error) {
	if _, err := m.Get(name); err != nil {
		return nil, err
	}
	m.logMu.Lock()
	defer m.logMu.Unlock()
	if m.logFns == nil {
		m.logFns = make(map[int]func([]byte, string))
	}
	m.logNext++
	id := m.logNext
	m.logFns[id] = fn
	return func() {
		m.logMu.Lock()
		defer m.logMu.Unlock()
		delete(m.logFns, id)
	}, nil
}

// feedLog hands a chunk to every log stream subscriber, as the capture
// writer does.
func (m *mockProcessManager) feedLog(data, id string) {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	for _, fn := range m.logFns {
		fn([]byte(data), id)
	}
}

func (m *mockProcessManager) logSubs() int {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	return len(m.logFns)
}

func (m *mockProcessManager) List() []ProcessInfo { return m.processes }
func (m *mockProcessManager) Get(name string) (ProcessInfo, error) {
	for _, p := range m.processes {
		if p.Name == name {
			return p, nil
		}
	}
	return ProcessInfo{}, fmt.Errorf("no such process: %s", name)
}
func (m *mockProcessManager) Start(name string) error {
	for _, p := range m.processes {
		if p.Name == name {
			if p.State == "RUNNING" {
				return fmt.Errorf("process already started: %s", name)
			}
			return nil
		}
	}
	return fmt.Errorf("no such process: %s", name)
}
func (m *mockProcessManager) Stop(name string) error {
	for _, p := range m.processes {
		if p.Name == name {
			if p.State != "RUNNING" {
				return fmt.Errorf("process not running: %s", name)
			}
			return nil
		}
	}
	return fmt.Errorf("no such process: %s", name)
}
func (m *mockProcessManager) Restart(name string) error {
	_, err := m.Get(name)
	return err
}
func (m *mockProcessManager) Signal(name string, sig string) error {
	if _, err := m.Get(name); err != nil {
		return err
	}
	valid := map[string]bool{"TERM": true, "HUP": true, "INT": true, "KILL": true, "USR1": true, "USR2": true, "QUIT": true}
	if !valid[strings.ToUpper(sig)] {
		return fmt.Errorf("invalid signal: %s", sig)
	}
	return nil
}
func (m *mockProcessManager) Attach(name string) (AttachSession, error) {
	if _, err := m.Get(name); err != nil {
		return nil, err
	}
	if m.attach == nil {
		return nil, fmt.Errorf("process not running: %s", name)
	}
	return m.attach, nil
}

// mockSession records an attach session's input and release.
type mockSession struct {
	in       chan []byte
	released chan struct{}
}

func (s *mockSession) Write(data []byte) error { s.in <- data; return nil }
func (s *mockSession) Release()                { close(s.released) }

func (m *mockProcessManager) WriteStdin(name string, data []byte) error {
	_, err := m.Get(name)
	return err
}
func (m *mockProcessManager) ReadLog(name string, stream string, offset int64, length int) ([]byte, bool, error) {
	if _, err := m.Get(name); err != nil {
		return nil, false, err
	}
	return []byte("log output\n"), m.logTruncated, nil
}

// ReadLogFrom serves logHeld, the tail of a stream whose total is logTotal
// and whose generation is logGen ("g" by default).
func (m *mockProcessManager) ReadLogFrom(name, stream string, offset int64) ([]byte, int64, int64, string, error) {
	if _, err := m.Get(name); err != nil {
		return nil, 0, 0, "", err
	}
	gen := m.logGen
	if gen == "" {
		gen = "g"
	}
	oldest := m.logTotal - int64(len(m.logHeld))
	start := max(offset, oldest)
	if start >= m.logTotal {
		return nil, m.logTotal, m.logTotal, gen, nil
	}
	return m.logHeld[start-oldest:], start, m.logTotal, gen, nil
}
func (m *mockProcessManager) StartAllOrdered() []ActionResult   { return []ActionResult{} }
func (m *mockProcessManager) StopAllOrdered() []ActionResult    { return []ActionResult{} }
func (m *mockProcessManager) RestartAllOrdered() []ActionResult { return []ActionResult{} }
func (m *mockProcessManager) ShuttingDown() bool                { return false }

type mockGroupManager struct {
	groups []string
}

func (m *mockGroupManager) ListGroups() []string { return m.groups }
func (m *mockGroupManager) StartGroup(name string) error {
	for _, g := range m.groups {
		if g == name {
			return nil
		}
	}
	return fmt.Errorf("no such group: %s", name)
}
func (m *mockGroupManager) StopGroup(name string) error    { return m.StartGroup(name) }
func (m *mockGroupManager) RestartGroup(name string) error { return m.StartGroup(name) }

type mockConfigManager struct {
	cfg       any
	reloadFn  func() (config.ReloadResult, error)
	previewed bool
}

func (m *mockConfigManager) GetConfig() any { return m.cfg }
func (m *mockConfigManager) Reload() (config.ReloadResult, error) {
	if m.reloadFn != nil {
		return m.reloadFn()
	}
	return config.ReloadResult{Added: []string{"new"}, Changed: []string{"changed"}, Removed: []string{"removed"}}, nil
}

// PreviewReload reports a fixed diff and records that it ran, so tests can
// tell a preview from an applied reload.
func (m *mockConfigManager) ReloadGroups(groups []string) (config.ReloadResult, error) {
	if groups[0] == "nosuch" {
		return config.ReloadResult{}, fmt.Errorf("no such group: nosuch")
	}
	return config.ReloadResult{Changed: groups}, nil
}

func (m *mockConfigManager) PreviewReloadGroups(groups []string) (config.ReloadResult, error) {
	return config.ReloadResult{Changed: groups}, nil
}

func (m *mockConfigManager) Avail() ([]config.AvailEntry, error) {
	return []config.AvailEntry{{Name: "web", Group: "web", InUse: true, Autostart: true, Priority: 999}}, nil
}

func (m *mockConfigManager) PreviewReload() (config.ReloadResult, error) {
	m.previewed = true
	return config.ReloadResult{Added: []string{"new"}, Warnings: []string{"supervisor.nocleanup is not implemented yet and is ignored"}}, nil
}

// AddGroup and RemoveGroup know one group, "web": adding it is 409 (already
// active), anything else 404.
func (m *mockConfigManager) AddGroup(name string) error {
	if name == "web" {
		return fmt.Errorf("group already active: %s", name)
	}
	return fmt.Errorf("no such group: %s", name)
}

func (m *mockConfigManager) RemoveGroup(name string, _ bool) error {
	if name == "web" {
		return nil
	}
	return fmt.Errorf("no such group: %s", name)
}

type mockDaemonInfo struct {
	shuttingDown bool
	ready        bool
}

func (m *mockDaemonInfo) IsShuttingDown() bool { return m.shuttingDown }
func (m *mockDaemonInfo) Readiness(names []string) ([]string, []string, error) {
	for _, p := range names {
		if p == "unknown" {
			return nil, nil, fmt.Errorf("no such process: %s", p)
		}
	}
	if m.ready {
		return nil, nil, nil
	}
	if len(names) == 0 {
		names = []string{"web"}
	}
	return names, nil, nil
}
func (m *mockDaemonInfo) Version() map[string]string {
	return map[string]string{"version": "dev", "commit": "abc123"}
}
func (m *mockDaemonInfo) PID() int  { return 12345 }
func (m *mockDaemonInfo) Shutdown() {}

func testServer() (*Server, *mockProcessManager, *mockDaemonInfo) {
	pm := &mockProcessManager{
		processes: []ProcessInfo{
			{Name: "web", Group: "web", State: "RUNNING", PID: 1234, Uptime: 3600},
			{Name: "worker", Group: "worker", State: "STOPPED", PID: 0},
		},
	}
	gm := &mockGroupManager{groups: []string{"web", "worker"}}
	cm := &mockConfigManager{cfg: map[string]string{"test": "config"}}
	di := &mockDaemonInfo{ready: true}
	bus := events.NewBus(slog.New(slog.NewTextHandler(io.Discard, nil)))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srv := NewServer(Config{}, pm, gm, cm, di, bus, logger)
	return srv, pm, di
}

// --- Health endpoint tests ---

func TestHealthzOK(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("expected ok, got %s", body["status"])
	}
}

func TestHealthzShuttingDown(t *testing.T) {
	srv, _, di := testServer()
	di.shuttingDown = true
	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", w.Code)
	}
}

func TestHealthzNoAuth(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	req := httptest.NewRequest("GET", "/healthz", nil)
	req.RemoteAddr = "127.0.0.1:12345" // Simulate TCP connection.
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	// /healthz should work without auth.
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

// --- Readiness endpoint tests ---

func TestReadyzReady(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestReadyzNotReady(t *testing.T) {
	srv, _, di := testServer()
	di.ready = false
	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", w.Code)
	}
}

func TestReadyzWithProcessFilter(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/readyz?process=web,worker", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestReadyzWithUnknownProcess(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/readyz?process=unknown", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

// --- Process endpoint tests ---

func TestListProcesses(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected application/json, got %s", ct)
	}

	var procs []ProcessInfo
	if err := json.Unmarshal(w.Body.Bytes(), &procs); err != nil {
		t.Fatal(err)
	}
	if len(procs) != 2 {
		t.Fatalf("expected 2 processes, got %d", len(procs))
	}
}

func TestGetProcess(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/web", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestGetProcessNotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/nonexistent", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND, got %s", body["code"])
	}
}

func TestStartProcess(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/worker/start", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestStartProcessAlreadyRunning(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/web/start", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", w.Code)
	}
}

func TestStopProcess(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/web/stop", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestStopProcessNotRunning(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/worker/stop", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestRestartProcess(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/web/restart", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestSignalProcess(t *testing.T) {
	srv, _, _ := testServer()
	body := strings.NewReader(`{"signal":"HUP"}`)
	req := httptest.NewRequest("POST", "/api/v1/processes/web/signal", body)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestSignalProcessInvalid(t *testing.T) {
	srv, _, _ := testServer()
	body := strings.NewReader(`{"signal":"INVALID"}`)
	req := httptest.NewRequest("POST", "/api/v1/processes/web/signal", body)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

// The signal body is bounded (#322): a larger one is 413, also when it is
// valid JSON, and one just under the bound still works.
func TestSignalProcessBodyLimit(t *testing.T) {
	const frame = len(`{"pad":"","signal":"HUP"}`)
	for _, tc := range []struct {
		name string
		size int
		want int
	}{
		{"at the bound", maxSignalBody, http.StatusOK},
		{"over the bound", maxSignalBody + 1, http.StatusRequestEntityTooLarge},
		{"far over the bound", 1 << 20, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := testServer()
			body := `{"pad":"` + strings.Repeat("a", tc.size-frame) + `","signal":"HUP"}`
			w := httptest.NewRecorder()
			srv.mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/processes/web/signal", strings.NewReader(body)))
			if w.Code != tc.want {
				t.Fatalf("%d byte body: %d %s, want %d", len(body), w.Code, w.Body, tc.want)
			}
			if tc.want == http.StatusRequestEntityTooLarge && !strings.Contains(w.Body.String(), `"code":"TOO_LARGE"`) {
				t.Fatalf("body %s, want code TOO_LARGE", w.Body)
			}
		})
	}
}

func TestSignalProcessNoBody(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/web/signal", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestReadLog(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/web/log/stdout", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("expected text/plain, got %s", ct)
	}
}

func TestReadLogInvalidStream(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/web/log/invalid", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

// --- Group endpoint tests ---

func TestListGroups(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/groups", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestStartGroup(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/groups/web/start", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestStartGroupNotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/groups/nonexistent/start", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// --- Config endpoint tests ---

func TestGetConfig(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/config", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestReloadConfig(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/config/reload", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "reloaded" {
		t.Fatalf("expected reloaded, got %v", body["status"])
	}
}

// dry_run=true (ctl reread) must preview the diff and never apply it.
func TestReloadConfigDryRunOnlyPreviews(t *testing.T) {
	pm := &mockProcessManager{}
	gm := &mockGroupManager{}
	reloaded := false
	cm := &mockConfigManager{reloadFn: func() (config.ReloadResult, error) {
		reloaded = true
		return config.ReloadResult{}, nil
	}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(Config{}, pm, gm, cm, &mockDaemonInfo{ready: true}, events.NewBus(logger), logger)

	req := httptest.NewRequest("POST", "/api/v1/config/reload?dry_run=true", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if reloaded || !cm.previewed {
		t.Fatalf("reloaded = %v, previewed = %v; want a preview only", reloaded, cm.previewed)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "preview" || fmt.Sprint(body["added"]) != "[new]" {
		t.Fatalf("body = %v, want status preview with added [new]", body)
	}
	// The preview reports the new config's warnings, so ctl reread shows them.
	if fmt.Sprint(body["warnings"]) != "[supervisor.nocleanup is not implemented yet and is ignored]" {
		t.Fatalf("warnings = %v, want the preview's warning", body["warnings"])
	}
}

// --- Version and Shutdown tests ---

func TestVersion(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/version", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["version"] != "dev" {
		t.Fatalf("expected dev, got %s", body["version"])
	}
}

func TestShutdown(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/shutdown", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestStartDuringShutdown(t *testing.T) {
	srv, _, di := testServer()
	di.shuttingDown = true
	req := httptest.NewRequest("POST", "/api/v1/processes/worker/start", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", w.Code)
	}
}

// --- Auth tests ---

func TestAuthRequiredOnTCP(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	req := httptest.NewRequest("GET", "/api/v1/processes", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Fatal("expected WWW-Authenticate header")
	}
}

func TestAuthValidCredentials(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	req := httptest.NewRequest("GET", "/api/v1/processes", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestAuthInvalidCredentials(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	req := httptest.NewRequest("GET", "/api/v1/processes", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.SetBasicAuth("admin", "wrong")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
}

func TestAuthSkippedOnUnixSocket(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	req := httptest.NewRequest("GET", "/api/v1/processes", nil)
	req.RemoteAddr = "" // Unix socket.
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 (auth skipped on unix), got %d", w.Code)
	}
}

// --- Content-Type tests ---

func TestAllEndpointsReturnJSON(t *testing.T) {
	srv, _, _ := testServer()
	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/v1/processes", ""},
		{"GET", "/api/v1/processes/web", ""},
		{"POST", "/api/v1/processes/web/stop", ""},
		{"POST", "/api/v1/processes/web/restart", ""},
		{"GET", "/api/v1/groups", ""},
		{"GET", "/api/v1/config", ""},
		{"GET", "/api/v1/version", ""},
		{"GET", "/healthz", ""},
		{"GET", "/readyz", ""},
	}

	for _, ep := range endpoints {
		var body io.Reader
		if ep.body != "" {
			body = strings.NewReader(ep.body)
		}
		req := httptest.NewRequest(ep.method, ep.path, body)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)

		ct := w.Header().Get("Content-Type")
		if ct != "application/json" {
			t.Errorf("%s %s: expected application/json, got %s", ep.method, ep.path, ct)
		}
	}
}

// --- Unix socket server tests ---

func TestUnixSocketServer(t *testing.T) {
	srv, _, _ := testServer()
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "test.sock")

	if err := srv.StartUnix(sockPath, 0770); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	// Verify socket exists.
	info, err := os.Stat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatal("expected socket file")
	}

	// Make a request over the socket.
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return net.Dial("unix", sockPath)
			},
		},
	}
	resp, err := client.Get("http://unix/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
}

func TestUnixSocketStaleCleanup(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "stale.sock")

	// Create a stale socket.
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()

	srv, _, _ := testServer()
	if err := srv.StartUnix(sockPath, 0770); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	if srv.UnixAddr() == "" {
		t.Fatal("expected non-empty unix addr")
	}
}

func TestUnixSocketCleanupOnShutdown(t *testing.T) {
	srv, _, _ := testServer()
	// Use /tmp directly to avoid long macOS temp paths exceeding Unix socket limit.
	sockPath := filepath.Join("/tmp", fmt.Sprintf("kahi-test-%d.sock", os.Getpid()))
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	if err := srv.StartUnix(sockPath, 0700); err != nil {
		t.Fatal(err)
	}
	_ = srv.Stop(context.Background())
}

// --- TCP server tests ---

func TestTCPServer(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash
	if err := srv.StartTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	addr := srv.TCPAddr()
	if addr == "" {
		t.Fatal("expected non-empty tcp addr")
	}

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
}

// A client that never finishes its request headers must be disconnected
// (slowloris); headers are read before authentication.
func TestTCPReadHeaderTimeout(t *testing.T) {
	original := readHeaderTimeout
	readHeaderTimeout = 200 * time.Millisecond
	defer func() { readHeaderTimeout = original }()

	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash
	if err := srv.StartTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	conn, err := net.Dial("tcp", srv.TCPAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("GET /api/v1/processes HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	_, err = io.ReadAll(conn)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("server kept a connection with incomplete headers open for 5s")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("connection closed after %v, want about 200ms", elapsed)
	}
}

func TestTCPAuthRequired(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	if err := srv.StartTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	addr := srv.TCPAddr()

	// Without auth.
	resp, err := http.Get("http://" + addr + "/api/v1/processes")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	// With auth.
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/v1/processes", nil)
	req.SetBasicAuth("admin", "secret")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp2.StatusCode)
	}
}

func TestStartTCPRefusesWithoutCredentials(t *testing.T) {
	cases := []struct {
		name string
		user string
		pass string
	}{
		{"no username and no password", "", ""},
		{"username but no password", "admin", ""},
		{"password but no username", "", "secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := testServer()
			srv.authUser = tc.user
			srv.authPass = tc.pass

			err := srv.StartTCP("127.0.0.1:0")
			if err == nil {
				_ = srv.Stop(context.Background())
				t.Fatal("expected StartTCP to refuse without credentials")
			}
			if !strings.Contains(err.Error(), "requires username/password") {
				t.Fatalf("unexpected error: %v", err)
			}
			if srv.TCPAddr() != "" {
				t.Fatal("expected no listener to be opened")
			}
		})
	}
}

func TestStartTCPRefusesLoopbackWithoutCredentials(t *testing.T) {
	// Loopback receives no exemption from the credential requirement.
	srv, _, _ := testServer()
	if err := srv.StartTCP("127.0.0.1:0"); err == nil {
		_ = srv.Stop(context.Background())
		t.Fatal("expected loopback StartTCP to refuse without credentials")
	}
}

// --- SSE tests ---

func TestEventStreamSSE(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash

	// Start TCP server for real SSE test.
	if err := srv.StartTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	addr := srv.TCPAddr()

	// Connect to event stream in background.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/api/v1/events/stream", nil)
	req.Header.Set("Accept", "text/event-stream")
	req.SetBasicAuth("admin", "secret")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected text/event-stream, got %s", ct)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("expected X-Accel-Buffering: no")
	}

	// Give the SSE connection time to establish.
	time.Sleep(100 * time.Millisecond)

	// Publish an event.
	srv.bus.Publish(events.Event{
		Type: events.ProcessStateRunning,
		Data: map[string]string{"name": "web"},
	})

	// Read from the stream with a timeout.
	buf := make([]byte, 1024)
	n, _ := resp.Body.Read(buf)
	data := string(buf[:n])
	if !strings.Contains(data, "PROCESS_STATE_RUNNING") {
		t.Fatalf("expected event in SSE stream, got: %s", data)
	}
}

func TestEventStreamWithTypeFilter(t *testing.T) {
	srv, _, _ := testServer()
	srv.authUser = "admin"
	srv.authPass = testPassHash
	if err := srv.StartTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()

	addr := srv.TCPAddr()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, "GET",
		"http://"+addr+"/api/v1/events/stream?types=PROCESS_STATE_RUNNING", nil)
	req.SetBasicAuth("admin", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("expected text/event-stream")
	}
}

func TestLogStreamSSENotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/nonexistent/log/stdout/stream", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// --- handleWriteStdin tests ---

func TestWriteStdin(t *testing.T) {
	srv, _, _ := testServer()
	body := strings.NewReader(`{"data":"hello"}`)
	req := httptest.NewRequest("POST", "/api/v1/processes/web/stdin", body)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "written" {
		t.Fatalf("expected written, got %s", resp["status"])
	}
}

func TestWriteStdinBadBody(t *testing.T) {
	srv, _, _ := testServer()
	body := strings.NewReader(`not json`)
	req := httptest.NewRequest("POST", "/api/v1/processes/web/stdin", body)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestWriteStdinNotFound(t *testing.T) {
	srv, _, _ := testServer()
	body := strings.NewReader(`{"data":"hello"}`)
	req := httptest.NewRequest("POST", "/api/v1/processes/nonexistent/stdin", body)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// --- handleStopGroup / handleRestartGroup tests ---

func TestStopGroup(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/groups/web/stop", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "stopped" {
		t.Fatalf("expected stopped, got %s", resp["status"])
	}
}

func TestRestartGroup(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/groups/web/restart", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "restarted" {
		t.Fatalf("expected restarted, got %s", resp["status"])
	}
}

func TestStopGroupNotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/groups/nonexistent/stop", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestRestartGroupNotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/groups/nonexistent/restart", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// --- handleRestartProcess not found ---

func TestRestartProcessNotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("POST", "/api/v1/processes/nonexistent/restart", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// --- checkPassword with bcrypt ---

func TestCheckPasswordBcrypt(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}
	hashStr := string(hash)

	if !checkPassword("correct", hashStr) {
		t.Fatal("expected checkPassword to return true for correct password")
	}
	if checkPassword("wrong", hashStr) {
		t.Fatal("expected checkPassword to return false for wrong password")
	}
}

func TestCheckPasswordEmpty(t *testing.T) {
	if !checkPassword("", "") {
		t.Fatal("expected true for empty password and empty hash")
	}
	if checkPassword("notempty", "") {
		t.Fatal("expected false for non-empty password with empty hash")
	}
}

// TestCheckPasswordRejectsPlaintext confirms the plaintext-equality fallback is
// gone: a non-bcrypt hash never matches, even when plain == hash.
func TestCheckPasswordRejectsPlaintext(t *testing.T) {
	if checkPassword("plaintextpw", "plaintextpw") {
		t.Fatal("plaintext equality must not authenticate; bcrypt-only required")
	}
	if checkPassword("secret", "secret") {
		t.Fatal("plaintext equality must not authenticate; bcrypt-only required")
	}
}

// --- Start and StartWithContext ---

func TestStart(t *testing.T) {
	srv, _, _ := testServer()
	if err := srv.Start(); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestStartWithContext(t *testing.T) {
	srv, _, _ := testServer()
	ctx := context.Background()
	if err := srv.StartWithContext(ctx); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

// --- errorCode UNAUTHORIZED ---

func TestErrorCodeUnauthorized(t *testing.T) {
	code := errorCode(http.StatusUnauthorized)
	if code != "UNAUTHORIZED" {
		t.Fatalf("expected UNAUTHORIZED, got %s", code)
	}
}

func TestErrorCodeDefault(t *testing.T) {
	code := errorCode(http.StatusInternalServerError)
	if code != "SERVER_ERROR" {
		t.Fatalf("expected SERVER_ERROR, got %s", code)
	}
}

// --- removeStaleSocket ---

func TestRemoveStaleSocketNonSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(path, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	err := removeStaleSocket(path)
	if err == nil {
		t.Fatal("expected error for non-socket file")
	}
	if !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("expected 'not a socket' in error, got: %s", err.Error())
	}
}

// shortSockPath returns a socket path under the 104-byte macOS limit.
func shortSockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "k")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "k.sock")
}

// A socket some daemon is listening on must be left alone (#110).
func TestRemoveStaleSocketRefusesLiveSocket(t *testing.T) {
	path := shortSockPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	err = removeStaleSocket(path)
	if err == nil || !strings.Contains(err.Error(), "another kahi daemon is running") {
		t.Fatalf("err = %v, want another-daemon refusal", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("live socket was removed: %v", err)
	}
}

// A socket file nobody listens on is stale and is removed.
func TestRemoveStaleSocketRemovesDeadSocket(t *testing.T) {
	path := shortSockPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the file after Close, as a crashed daemon would.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()

	if err := removeStaleSocket(path); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale socket still present: %v", err)
	}
}

func TestRemoveStaleSocketNonexistent(t *testing.T) {
	err := removeStaleSocket("/tmp/nonexistent-kahi-test-socket-path")
	if err != nil {
		t.Fatalf("expected nil for nonexistent path, got %v", err)
	}
}

// --- handleReloadConfig error path ---

func TestReloadConfigError(t *testing.T) {
	pm := &mockProcessManager{
		processes: []ProcessInfo{
			{Name: "web", Group: "web", State: "RUNNING", PID: 1234},
		},
	}
	gm := &mockGroupManager{groups: []string{"web"}}
	cm := &mockConfigManager{
		cfg: map[string]string{"test": "config"},
		reloadFn: func() (config.ReloadResult, error) {
			return config.ReloadResult{}, fmt.Errorf("config parse error: invalid TOML")
		},
	}
	di := &mockDaemonInfo{ready: true}
	bus := events.NewBus(slog.New(slog.NewTextHandler(io.Discard, nil)))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srv := NewServer(Config{}, pm, gm, cm, di, bus, logger)

	req := httptest.NewRequest("POST", "/api/v1/config/reload", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "SERVER_ERROR" {
		t.Fatalf("expected SERVER_ERROR, got %s", body["code"])
	}
}

// --- ReadLog with query parameters ---

func TestReadLogWithParams(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/web/log/stderr?offset=100&length=500", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

// ADR-048: the cap is the largest buffer FUNC-086 allows; a length up to it
// reaches the buffer, which returns at most what it holds.
func TestReadLogLengthExceedsMax(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/web/log/stdout?length=16777217", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "length exceeds maximum of 16777216") {
		t.Errorf("body = %s", w.Body.String())
	}
}

func TestReadLogLengthAtMax(t *testing.T) {
	for _, length := range []string{"65537", "100000", "16777216"} {
		srv, _, _ := testServer()
		req := httptest.NewRequest("GET", "/api/v1/processes/web/log/stdout?length="+length, nil)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("length=%s: expected 200, got %d", length, w.Code)
		}
	}
}

func TestReadLogNotFound(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/nonexistent/log/stdout", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

// --- Readyz with process filter not ready ---

func TestReadyzProcessFilterNotReady(t *testing.T) {
	srv, _, di := testServer()
	di.ready = false
	req := httptest.NewRequest("GET", "/readyz?process=web,worker", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "not_ready" {
		t.Fatalf("expected not_ready, got %v", body["status"])
	}
}

// --- UnixAddr and TCPAddr when not started ---

func TestUnixAddrEmpty(t *testing.T) {
	srv, _, _ := testServer()
	if addr := srv.UnixAddr(); addr != "" {
		t.Fatalf("expected empty, got %s", addr)
	}
}

func TestTCPAddrEmpty(t *testing.T) {
	srv, _, _ := testServer()
	if addr := srv.TCPAddr(); addr != "" {
		t.Fatalf("expected empty, got %s", addr)
	}
}

// --- classifyError ---

func TestClassifyErrorNotRunning(t *testing.T) {
	code := classifyError(fmt.Errorf("process not running"))
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", code)
	}
}

func TestClassifyErrorStdinPipeBroken(t *testing.T) {
	if code := classifyError(fmt.Errorf("stdin pipe broken for web")); code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", code)
	}
}

func TestClassifyErrorDoesNotAcceptStdin(t *testing.T) {
	code := classifyError(fmt.Errorf("process does not accept stdin"))
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", code)
	}
}

func TestClassifyErrorAlreadyRunning(t *testing.T) {
	code := classifyError(fmt.Errorf("already running"))
	if code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", code)
	}
}

func TestClassifyErrorDefault(t *testing.T) {
	code := classifyError(fmt.Errorf("some unknown error"))
	if code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", code)
	}
}

// --- LogStream SSE invalid stream ---

func TestLogStreamSSEInvalidStream(t *testing.T) {
	srv, _, _ := testServer()
	req := httptest.NewRequest("GET", "/api/v1/processes/web/log/invalid/stream", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

// The mux's own 404 and 405 under /api/ are JSON like every other API error;
// the 405 keeps its Allow header (FUNC-026).
func TestMuxErrorsAreJSONUnderAPI(t *testing.T) {
	srv, _, _ := testServer()
	for _, tc := range []struct {
		method, path string
		status       int
		msg, code    string
	}{
		{"GET", "/api/v1/shutdown", http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED"},
		{"DELETE", "/api/v1/processes", http.StatusMethodNotAllowed, "method not allowed", "METHOD_NOT_ALLOWED"},
		{"GET", "/api/v1/nosuchroute", http.StatusNotFound, "not found", "NOT_FOUND"},
	} {
		w := httptest.NewRecorder()
		srv.handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status ||
			body["error"] != tc.msg || body["code"] != tc.code {
			t.Errorf("%s %s: %d %s, want %d {error: %q, code: %q}", tc.method, tc.path, w.Code, w.Body, tc.status, tc.msg, tc.code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s %s: Content-Type %q", tc.method, tc.path, ct)
		}
		if tc.status == http.StatusMethodNotAllowed && w.Header().Get("Allow") == "" {
			t.Errorf("%s %s: no Allow header", tc.method, tc.path)
		}
	}

	// Outside /api/ the mux's plain responses stay.
	w := httptest.NewRecorder()
	srv.handler.ServeHTTP(w, httptest.NewRequest("GET", "/nosuchpage", nil))
	if w.Code != http.StatusNotFound || w.Header().Get("Content-Type") == "application/json" {
		t.Errorf("GET /nosuchpage: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

// A read whose bytes start after the beginning of the captured output says
// so, so the Web UI can drop a partial first line (FUNC-079, FUNC-086).
func TestReadLogTruncatedHeader(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		srv, pm, _ := testServer()
		pm.logTruncated = truncated
		req := httptest.NewRequest("GET", "/api/v1/processes/web/log/stdout?length=65536", nil)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
		got := w.Header().Get("X-Kahi-Log-Truncated")
		if truncated && got != "true" {
			t.Errorf("truncated read: X-Kahi-Log-Truncated = %q, want true", got)
		}
		if !truncated && got != "" {
			t.Errorf("complete read: X-Kahi-Log-Truncated = %q, want unset", got)
		}
	}
}

// groups=a,b limits a reload; avail lists the config file (FUNC-085).
func TestReloadGroupsAndAvail(t *testing.T) {
	srv, _, _ := testServer()
	do := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	if w := do("POST", "/api/v1/config/reload?groups=web,%20worker"); w.Code != 200 || !strings.Contains(w.Body.String(), `"changed":["web","worker"]`) {
		t.Errorf("groups: %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/v1/config/reload?groups=web&dry_run=true"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"preview"`) {
		t.Errorf("preview groups: %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/v1/config/reload?groups=nosuch"); w.Code != 400 || !strings.Contains(w.Body.String(), "no such group: nosuch") || !strings.Contains(w.Body.String(), `"code":"UNKNOWN_GROUP"`) {
		t.Errorf("unknown group: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/v1/config/avail"); w.Code != 200 || !strings.Contains(w.Body.String(), `"group":"web"`) || !strings.Contains(w.Body.String(), `"in_use":true`) {
		t.Errorf("avail: %d %s", w.Code, w.Body)
	}
}
