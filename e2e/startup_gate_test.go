//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The API listens before the daemon has loaded its programs (the sockets are
// bound before the privilege drop, the config is loaded after it). Every
// request waits for the load (#317, ADR-055): the first /healthz "ok" comes
// only after "programs loaded" is logged, and /readyz never reports a loaded
// but not yet started autostart program as failing, nor an empty set as
// ready.
func TestStartup_RequestsWaitForConfigLoad(t *testing.T) {
	t.Parallel()
	dir := shortDir(t)
	socket := filepath.Join(dir, "kahi.sock")
	// 5000 stopped instances make the load take several milliseconds, longer
	// than the socket poll below and the first /healthz round trip; tiny
	// capture buffers keep the daemon near 110 MB.
	var cfg strings.Builder
	cfg.WriteString("[supervisor]\nshutdown_timeout = 10\n\n[server.unix]\nfile = \"" + socket + "\"\n\n")
	for _, name := range []string{"a"} {
		cfg.WriteString("[programs." + name + "]\ncommand = \"/bin/sleep 300\"\nautostart = false\nnumprocs = 5000\n" +
			"stdout_capture_maxbytes = \"1KB\"\nstderr_capture_maxbytes = \"1KB\"\n\n")
	}
	// startsecs keeps it STARTING, so /readyz has it pending.
	cfg.WriteString("[programs.slow]\ncommand = \"/bin/sleep 300\"\nstartsecs = 30\nstopwaitsecs = 2\n")
	cfgPath := filepath.Join(dir, "kahi.toml")
	if err := os.WriteFile(cfgPath, []byte(cfg.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	out := daemonOutput(t)
	cmd := exec.Command(kahiBinary, "daemon", "-c", cfgPath)
	cmd.Dir = dir
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopDaemon(t, cmd, socket) })

	// Poll for the socket every millisecond (waitForSocket polls every
	// 100 ms, longer than the load).
	deadline := time.Now().Add(10 * time.Second)
	for {
		if fi, err := os.Lstat(socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no socket within 10s")
		}
		time.Sleep(time.Millisecond)
	}

	hc := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	get := func(path string) (int, map[string]any, error) {
		resp, err := hc.Get("http://unix" + path)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		return resp.StatusCode, body, nil
	}

	var wg sync.WaitGroup
	var healthErr, readyErr string
	wg.Go(func() {
		// Until the daemon accepts connections a request can fail; retry
		// only those. The first answer is the one that counts.
		for time.Now().Before(deadline) {
			status, body, err := get("/healthz")
			if err != nil {
				time.Sleep(time.Millisecond)
				continue
			}
			logged, _ := os.ReadFile(out.Name())
			switch {
			case status != http.StatusOK || body["status"] != "ok":
				healthErr = "first /healthz answer: " + http.StatusText(status)
			case !strings.Contains(string(logged), `"msg":"programs loaded"`):
				healthErr = "/healthz answered ok before the daemon logged \"programs loaded\""
			}
			return
		}
		healthErr = "/healthz never answered"
	})
	wg.Go(func() {
		for time.Now().Before(deadline) {
			status, body, err := get("/readyz")
			if err != nil {
				time.Sleep(time.Millisecond)
				continue
			}
			pending, _ := body["pending"].([]any)
			failing, _ := body["failing"].([]any)
			if status != http.StatusServiceUnavailable || len(failing) != 0 || len(pending) != 1 || pending[0] != "slow" {
				b, _ := json.Marshal(body)
				readyErr = "first /readyz answer: " + http.StatusText(status) + " " + string(b) + "; want 503 with slow pending, none failing"
			}
			return
		}
		readyErr = "/readyz never answered"
	})
	wg.Wait()
	if healthErr != "" {
		t.Error(healthErr)
	}
	if readyErr != "" {
		t.Error(readyErr)
	}
}
