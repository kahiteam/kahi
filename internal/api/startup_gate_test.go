package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kahiteam/kahi/internal/events"
)

// The API holds every request until the supervisor has loaded its config
// (#317, ADR-055).

func gatedServer(loaded <-chan struct{}) *Server {
	pm := &mockProcessManager{processes: []ProcessInfo{{Name: "web", Group: "web", State: "RUNNING"}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServer(Config{Loaded: loaded}, pm, &mockGroupManager{groups: []string{"web"}},
		&mockConfigManager{}, &mockDaemonInfo{ready: true}, events.NewBus(logger), logger)
}

func serveAsync(h http.Handler, r *http.Request) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		out <- w
	}()
	return out
}

func TestStartupGateHoldsUntilLoaded(t *testing.T) {
	loaded := make(chan struct{})
	srv := gatedServer(loaded)
	paths := []string{"/healthz", "/readyz", "/api/v1/processes/web"}
	held := make([]<-chan *httptest.ResponseRecorder, len(paths))
	for i, path := range paths {
		held[i] = serveAsync(srv.handler, httptest.NewRequest("GET", path, nil))
	}
	time.Sleep(50 * time.Millisecond)
	for i, res := range held {
		select {
		case w := <-res:
			t.Fatalf("%s answered %d before the config was loaded", paths[i], w.Code)
		default:
		}
	}
	close(loaded)
	for i, res := range held {
		select {
		case w := <-res:
			if w.Code != http.StatusOK {
				t.Errorf("%s after load: %d %s", paths[i], w.Code, w.Body)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s still held after the load", paths[i])
		}
	}
	// Once loaded, requests pass at once.
	w := httptest.NewRecorder()
	srv.handler.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/healthz after load: %d", w.Code)
	}
}

func TestStartupGateTimesOutWithStarting(t *testing.T) {
	old := startupWait
	startupWait = 50 * time.Millisecond
	t.Cleanup(func() { startupWait = old })

	srv := gatedServer(make(chan struct{}))
	w := httptest.NewRecorder()
	srv.handler.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/processes", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "STARTING" || body["error"] != "daemon is starting" {
		t.Fatalf("body %v, want STARTING", body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type %q", ct)
	}
}

func TestStartupGateReleasedByStop(t *testing.T) {
	srv := gatedServer(make(chan struct{}))
	res := serveAsync(srv.handler, httptest.NewRequest("GET", "/healthz", nil))
	start := time.Now()
	_ = srv.Stop(context.Background())
	select {
	case w := <-res:
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503 STARTING", w.Code)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("released after %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not release a waiting request")
	}
}

func TestStartupGateHonoursClientCancel(t *testing.T) {
	srv := gatedServer(make(chan struct{}))
	ctx, cancel := context.WithCancel(context.Background())
	res := serveAsync(srv.handler, httptest.NewRequest("GET", "/healthz", nil).WithContext(ctx))
	cancel()
	select {
	case <-res:
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled request stayed held")
	}
}

// Without a Loaded channel (tests, embedders) nothing waits.
func TestStartupGateNilPassesThrough(t *testing.T) {
	srv := gatedServer(nil)
	w := httptest.NewRecorder()
	srv.handler.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
}
