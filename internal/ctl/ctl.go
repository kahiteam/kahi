// Package ctl implements the CLI control client for communicating
// with a running Kahi daemon over its Unix socket or TCP API.
package ctl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kahiteam/kahi/internal/config"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	// dialTimeout bounds connecting, so a missing daemon fails fast.
	dialTimeout = 5 * time.Second
	// defaultQueryTimeout bounds a request the daemon answers at once; it
	// only catches a daemon that stopped responding.
	defaultQueryTimeout = 30 * time.Second
)

// Client communicates with a Kahi daemon API.
//
// There is no overall timeout on the HTTP client: actions that wait on
// processes (start, stop, restart, all, groups) take as long as the daemon
// needs, which it bounds itself through each process's stopwaitsecs.
// Queries are bounded by queryTimeout, actions by actionTimeout when set
// (#222).
type Client struct {
	httpClient    *http.Client
	baseURL       string
	username      string
	password      string
	queryTimeout  time.Duration
	actionTimeout time.Duration
	// dial opens a raw connection to the daemon, for attach (ADR-044).
	dial func(ctx context.Context) (net.Conn, error)
}

// NewUnixClient creates a client that connects via Unix socket.
func NewUnixClient(socketPath string) *Client {
	dialer := &net.Dialer{Timeout: dialTimeout}
	return &Client{
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return dialer.DialContext(ctx, "unix", socketPath)
				},
			},
		},
		baseURL:      "http://unix",
		queryTimeout: defaultQueryTimeout,
		dial: func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
}

// NewTCPClient creates a client that connects via TCP.
func NewTCPClient(addr, username, password string) *Client {
	dialer := &net.Dialer{Timeout: dialTimeout}
	return &Client{
		httpClient:   &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}},
		baseURL:      "http://" + addr,
		username:     username,
		password:     password,
		queryTimeout: defaultQueryTimeout,
		dial: func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		},
	}
}

// SetQueryTimeout bounds each query, the dial included; completion uses a
// short one (FUNC-037).
func (c *Client) SetQueryTimeout(d time.Duration) {
	c.queryTimeout = d
}

// Processes returns every process the daemon manages, sorted by name.
func (c *Client) Processes() ([]ProcessInfo, error) {
	resp, err := c.do("GET", "/api/v1/processes", nil)
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, responseError(resp)
	}
	var procs []ProcessInfo
	if err := json.NewDecoder(resp.Body).Decode(&procs); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	sort.Slice(procs, func(i, j int) bool { return procs[i].Name < procs[j].Name })
	return procs, nil
}

// SetActionTimeout bounds actions that wait on processes (start, stop,
// restart, all, groups). 0, the default, waits as long as the daemon works.
func (c *Client) SetActionTimeout(d time.Duration) {
	c.actionTimeout = d
}

// cancelOnClose releases a request's context once its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// do sends a query, bounded by queryTimeout.
func (c *Client) do(method, path string, body io.Reader) (*http.Response, error) {
	return c.doWithin(c.queryTimeout, method, path, body)
}

// doWithin sends a request bounded by timeout; 0 means no bound.
func (c *Client) doWithin(timeout time.Duration, method, path string, body io.Reader) (*http.Response, error) {
	ctx, cancel := context.Background(), context.CancelFunc(func() {})
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		cancel()
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.username != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

func (c *Client) doJSON(method, path string, body io.Reader) (map[string]any, error) {
	return c.doJSONWithin(c.queryTimeout, method, path, body)
}

// doAction sends an action that waits on processes, bounded only by
// actionTimeout.
func (c *Client) doAction(method, path string, body io.Reader) (map[string]any, error) {
	result, err := c.doJSONWithin(c.actionTimeout, method, path, body)
	if err != nil && c.actionTimeout > 0 && errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("daemon still working after %s", c.actionTimeout)
	}
	return result, err
}

func (c *Client) doJSONWithin(timeout time.Duration, method, path string, body io.Reader) (map[string]any, error) {
	resp, err := c.doWithin(timeout, method, path, body)
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}

	if resp.StatusCode >= 400 {
		msg := "unknown error"
		if e, ok := result["error"].(string); ok {
			msg = e
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return result, nil
}

// responseError returns the API's error message from a 4xx or 5xx response.
// Endpoints that answer with a JSON array must check the status first: an
// error body is an object, and decoding it as the array would report a
// decode error instead of, say, "authentication required".
func responseError(resp *http.Response) error {
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && body.Error != "" {
		return errors.New(body.Error)
	}
	return fmt.Errorf("server error (status %d)", resp.StatusCode)
}

// ProcessInfo is the JSON structure returned by the API.
type ProcessInfo struct {
	Name        string `json:"name"`
	Group       string `json:"group"`
	Program     string `json:"program,omitempty"`
	State       string `json:"state"`
	StateCode   int    `json:"statecode"`
	PID         int    `json:"pid"`
	Uptime      int64  `json:"uptime"`
	Description string `json:"description"`
	ExitStatus  int    `json:"exitstatus"`
	ExitSignal  string `json:"exitsignal,omitempty"`
}

// --- Process control operations ---

// Start starts a process by name.
func (c *Client) Start(name string) error {
	_, err := c.doAction("POST", "/api/v1/processes/"+url.PathEscape(name)+"/start", nil)
	return err
}

// Stop stops a process by name.
func (c *Client) Stop(name string) error {
	_, err := c.doAction("POST", "/api/v1/processes/"+url.PathEscape(name)+"/stop", nil)
	return err
}

// Restart restarts a process by name.
func (c *Client) Restart(name string) error {
	_, err := c.doAction("POST", "/api/v1/processes/"+url.PathEscape(name)+"/restart", nil)
	return err
}

// Signal sends a signal to a process and returns the signal's name as the
// daemon reports it ("SIGHUP").
func (c *Client) Signal(name, sig string) (string, error) {
	body, err := json.Marshal(map[string]string{"signal": sig})
	if err != nil {
		return "", err
	}
	result, err := c.doJSON("POST", "/api/v1/processes/"+url.PathEscape(name)+"/signal", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	if s, ok := result["signal"].(string); ok && s != "" {
		return s, nil
	}
	return sig, nil
}

// ActionResult is one process's outcome of a bulk action (FUNC-083):
// Status is "ok", "skipped" or "error".
type ActionResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// All runs action ("start", "stop" or "restart") on every process through
// the ordered bulk API and returns one result per process.
func (c *Client) All(action string) ([]ActionResult, error) {
	result, err := c.doAction("POST", "/api/v1/all/"+action, nil)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result["results"])
	if err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	var results []ActionResult
	if err := json.Unmarshal(raw, &results); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	return results, nil
}

// AddGroup activates a group the daemon's config defines that was removed at
// runtime (FUNC-011).
func (c *Client) AddGroup(name string) error {
	_, err := c.doAction("POST", "/api/v1/groups/"+url.PathEscape(name)+"/add", nil)
	return err
}

// RemoveGroup removes a group whose processes are all stopped (FUNC-011);
// with stop, the daemon stops them first.
func (c *Client) RemoveGroup(name string, stop bool) error {
	path := "/api/v1/groups/" + url.PathEscape(name) + "/remove"
	if stop {
		path += "?stop=true"
	}
	_, err := c.doAction("POST", path, nil)
	return err
}

// StartGroup starts all processes in a group.
func (c *Client) StartGroup(name string) error {
	_, err := c.doAction("POST", "/api/v1/groups/"+url.PathEscape(name)+"/start", nil)
	return err
}

// StopGroup stops all processes in a group.
func (c *Client) StopGroup(name string) error {
	_, err := c.doAction("POST", "/api/v1/groups/"+url.PathEscape(name)+"/stop", nil)
	return err
}

// RestartGroup restarts all processes in a group.
func (c *Client) RestartGroup(name string) error {
	_, err := c.doAction("POST", "/api/v1/groups/"+url.PathEscape(name)+"/restart", nil)
	return err
}

// --- Status display ---

// StatusOptions configures status output formatting.
type StatusOptions struct {
	JSON    bool
	NoColor bool
}

// Status retrieves and formats process status.
func (c *Client) Status(names []string, jsonOutput bool, w io.Writer) error {
	return c.StatusWithOptions(names, StatusOptions{JSON: jsonOutput}, w)
}

// StatusWithOptions retrieves and formats process status with full options.
func (c *Client) StatusWithOptions(names []string, opts StatusOptions, w io.Writer) error {
	resp, err := c.do("GET", "/api/v1/processes", nil)
	if err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return responseError(resp)
	}

	var procs []ProcessInfo
	if err := json.NewDecoder(resp.Body).Decode(&procs); err != nil {
		return fmt.Errorf("invalid response: %w", err)
	}

	// Filter by targets if specified: names, name:* or all.
	if len(names) > 0 {
		procs = MatchTargets(procs, names)
	}

	if opts.JSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(procs)
	}

	useColor := !opts.NoColor && isTerminal(w)
	return formatStatusTable(procs, w, useColor)
}

// FormatStatusTable formats processes as an aligned table. Exported for testing.
func FormatStatusTable(procs []ProcessInfo, w io.Writer, color bool) error {
	return formatStatusTable(procs, w, color)
}

func formatStatusTable(procs []ProcessInfo, w io.Writer, color bool) error {
	// Sort by name.
	sort.Slice(procs, func(i, j int) bool {
		return procs[i].Name < procs[j].Name
	})

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	header := "STATE"
	if color {
		header = colorState(header)
	}
	_, _ = fmt.Fprintf(tw, "NAME\t%s\tPID\tUPTIME\tDESCRIPTION\n", header)

	for _, p := range procs {
		state := p.State
		if color {
			state = colorState(p.State)
		}

		pid := "-"
		if p.PID > 0 {
			pid = fmt.Sprintf("%d", p.PID)
		}

		uptime := "-"
		if p.Uptime > 0 {
			uptime = formatDuration(time.Duration(p.Uptime) * time.Second)
		}

		desc := p.Description
		if p.State == "EXITED" {
			desc = fmt.Sprintf("exit %d", p.ExitStatus)
			if p.ExitSignal != "" {
				desc = "killed by " + p.ExitSignal
			}
		}

		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.Name, state, pid, uptime, desc)
	}
	return tw.Flush()
}

// colorState wraps every state, coloured or not, in escape codes of the same
// byte length: tabwriter counts escape bytes as width, so cells with and
// without colour would otherwise misalign the columns after them.
func colorState(state string) string {
	code := "39" // default foreground
	switch state {
	case "RUNNING":
		code = "32"
	case "FATAL":
		code = "31"
	case "STARTING", "BACKOFF", "STOPPING":
		code = "33"
	}
	return "\033[" + code + "m" + state + "\033[0m"
}

func formatDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, minutes)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

func isTerminal(w io.Writer) bool {
	if f, ok := w.(*os.File); ok {
		stat, _ := f.Stat()
		return stat != nil && (stat.Mode()&os.ModeCharDevice) != 0
	}
	return false
}

// --- Log tailing ---

// Tail reads log output from a process.
func (c *Client) Tail(name, stream string, bytes int, w io.Writer) error {
	if stream == "" {
		stream = "stdout"
	}
	path := fmt.Sprintf("/api/v1/processes/%s/log/%s?length=%d", url.PathEscape(name), stream, bytes)
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		var errBody map[string]string
		if err := json.NewDecoder(resp.Body).Decode(&errBody); err != nil {
			return fmt.Errorf("server error (status %d)", resp.StatusCode)
		}
		return fmt.Errorf("%s", errBody["error"])
	}

	_, err = io.Copy(w, resp.Body)
	return err
}

// TailFollow streams log output via SSE.
func (c *Client) TailFollow(ctx context.Context, name, stream string, w io.Writer) error {
	if stream == "" {
		stream = "stdout"
	}
	path := fmt.Sprintf("/api/v1/processes/%s/log/%s/stream", url.PathEscape(name), stream)
	// The daemon closes the stream of a client that falls behind (ADR-033);
	// tail -f then reconnects with the last event id, and the server
	// replays what the buffer still holds. It gives up after
	// tailReconnects failed connects in a row.
	lastID := ""
	failures := 0
	for {
		resp, err := c.openStream(ctx, path, lastID)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if lastID == "" {
				return fmt.Errorf("connection failed: %w", err)
			}
			if failures++; failures >= tailReconnects {
				return fmt.Errorf("log stream lost: %w", err)
			}
			if !sleepCtx(ctx, tailReconnectDelay) {
				return nil
			}
			continue
		}
		if resp.StatusCode >= 400 {
			err := responseError(resp)
			_ = resp.Body.Close()
			return err
		}
		failures = 0
		id, _ := copySSEData(ctx, resp.Body, w)
		_ = resp.Body.Close()
		if ctx.Err() != nil {
			return nil
		}
		if id != "" {
			lastID = id
		}
		if !sleepCtx(ctx, tailReconnectDelay) {
			return nil
		}
	}
}

// tail -f reconnect policy: tailReconnects failed connects in a row end it,
// tailReconnectDelay apart. Variables so tests can shorten them.
var (
	tailReconnects     = 3
	tailReconnectDelay = 500 * time.Millisecond
)

func (c *Client) openStream(ctx context.Context, path, lastID string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	if c.username != "" {
		req.SetBasicAuth(c.username, c.password)
	}
	return c.httpClient.Do(req)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// copySSEData writes the data of each log event to w exactly as sent: the
// event's "data:" lines joined with newlines, as an EventSource does, and
// nothing added. A chunk of output that ends mid-line then continues on the
// same line with the next event, instead of each chunk ending a line (#190).
// Named events (event: reset) carry no output and are not written. It
// returns the id of the last event written, for a resume.
func copySSEData(ctx context.Context, body io.Reader, w io.Writer) (lastID string, err error) {
	rd := bufio.NewReader(body)
	var data []string
	id, event := "", ""
	for {
		line, err := rd.ReadString('\n')
		if line != "" && err == nil {
			line = strings.TrimSuffix(line, "\n")
			switch {
			case line == "":
				if data != nil && event == "" {
					_, _ = io.WriteString(w, strings.Join(data, "\n"))
				}
				if id != "" {
					lastID = id
				}
				data, id, event = nil, "", ""
			case strings.HasPrefix(line, "data: "):
				data = append(data, line[len("data: "):])
			case line == "data:":
				data = append(data, "")
			case strings.HasPrefix(line, "id: "):
				id = line[len("id: "):]
			case strings.HasPrefix(line, "event: "):
				event = line[len("event: "):]
			}
		}
		if err != nil {
			if err == io.EOF || ctx.Err() != nil {
				return lastID, nil
			}
			return lastID, err
		}
	}
}

// --- Daemon operations ---

// Shutdown initiates daemon shutdown.
func (c *Client) Shutdown() error {
	_, err := c.doJSON("POST", "/api/v1/shutdown", nil)
	return err
}

// Reload triggers config reload.
// Reload reloads the config; with groups, only those groups (FUNC-085).
func (c *Client) Reload(groups ...string) (map[string]any, error) {
	return c.doJSON("POST", "/api/v1/config/reload"+groupsQuery("?", groups), nil)
}

func groupsQuery(sep string, groups []string) string {
	if len(groups) == 0 {
		return ""
	}
	return sep + "groups=" + url.QueryEscape(strings.Join(groups, ","))
}

// Avail lists the programs and pools of the daemon's config file
// (FUNC-085).
func (c *Client) Avail() ([]config.AvailEntry, error) {
	resp, err := c.do("GET", "/api/v1/config/avail", nil)
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, responseError(resp)
	}
	var out []config.AvailEntry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	return out, nil
}

// Version returns daemon version info.
func (c *Client) Version() (map[string]any, error) {
	return c.doJSON("GET", "/api/v1/version", nil)
}

// PID returns the daemon PID.
func (c *Client) PID(name string) (string, error) {
	if name == "" {
		// Daemon PID -- use version endpoint which includes PID.
		result, err := c.doJSON("GET", "/api/v1/version", nil)
		if err != nil {
			return "", err
		}
		if pid, ok := result["pid"]; ok {
			return fmt.Sprintf("%v", pid), nil
		}
		return "", fmt.Errorf("pid not available from version endpoint")
	}

	// Process PID.
	resp, err := c.do("GET", "/api/v1/processes/"+url.PathEscape(name), nil)
	if err != nil {
		return "", fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The API's own error: "no such process: {name}" is its 404 text; a
	// 401 or 500 is not reported as a missing process.
	if resp.StatusCode >= 400 {
		return "", responseError(resp)
	}
	var info ProcessInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", fmt.Errorf("invalid response: %w", err)
	}
	return fmt.Sprintf("%d", info.PID), nil
}

// --- Health checks ---

// Health checks daemon liveness.
func (c *Client) Health() (string, error) {
	resp, err := c.do("GET", "/healthz", nil)
	if err != nil {
		return "", fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("invalid response: %w", err)
	}
	// An error body instead of a status, such as 503 STARTING from a daemon
	// that has not loaded its config within the API's wait (#317).
	if body["status"] == "" && body["error"] != "" {
		return "", errors.New(body["error"])
	}
	return body["status"], nil
}

// WaitGone polls the daemon until it no longer answers, for a shutdown that
// should finish before the CLI returns (FUNC-036). It reports whether the
// daemon was gone within timeout.
func (c *Client) WaitGone(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		resp, err := c.do("GET", "/healthz", nil)
		if err != nil {
			return true
		}
		_ = resp.Body.Close()
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ProcessPIDs returns the running processes and their pids, sorted by name,
// for kahi ctl pid all (FUNC-036).
func (c *Client) ProcessPIDs() ([]ProcessInfo, error) {
	resp, err := c.do("GET", "/api/v1/processes", nil)
	if err != nil {
		return nil, fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, responseError(resp)
	}
	var procs []ProcessInfo
	if err := json.NewDecoder(resp.Body).Decode(&procs); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	running := procs[:0]
	for _, p := range procs {
		if p.PID > 0 {
			running = append(running, p)
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].Name < running[j].Name })
	return running, nil
}

// Ready checks daemon readiness, optionally filtering by process names.
func (c *Client) Ready(processes []string) (string, error) {
	path := "/readyz"
	if len(processes) > 0 {
		escaped := make([]string, len(processes))
		for i, p := range processes {
			escaped[i] = url.QueryEscape(p)
		}
		path += "?process=" + strings.Join(escaped, ",")
	}
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return "", fmt.Errorf("connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("invalid response: %w", err)
	}
	// An unknown process name is a 400 with an error, not a status.
	if msg, ok := body["error"].(string); ok {
		return "", fmt.Errorf("%s", msg)
	}
	status, _ := body["status"].(string)
	return status, nil
}

// Reread previews config changes without applying.
func (c *Client) Reread(groups ...string) (map[string]any, error) {
	return c.doJSON("POST", "/api/v1/config/reload?dry_run=true"+groupsQuery("&", groups), nil)
}

// WriteStdin writes data to a process's stdin.
func (c *Client) WriteStdin(name, data string) error {
	// json.Marshal escapes quotes, backslashes and control characters.
	body, err := json.Marshal(map[string]string{"data": data + "\n"})
	if err != nil {
		return err
	}
	_, err = c.doJSON("POST", "/api/v1/processes/"+url.PathEscape(name)+"/stdin",
		bytes.NewReader(body))
	return err
}

// MatchTargets returns the processes the targets name, in procs order: a
// process name, name:* (the processes of that group, else of that program,
// as the daemon resolves it, ADR-034) or all. The result is empty, not nil,
// when nothing matches (--json prints [], #189).
func MatchTargets(procs []ProcessInfo, targets []string) []ProcessInfo {
	byName := map[string]bool{}
	groups := map[string]bool{}
	all := false
	for _, t := range targets {
		switch g, ok := strings.CutSuffix(t, ":*"); {
		case t == "all":
			all = true
		case ok:
			groups[g] = true
		default:
			byName[t] = true
		}
	}
	hasGroup := map[string]bool{}
	for _, p := range procs {
		hasGroup[p.Group] = true
	}
	out := []ProcessInfo{}
	for _, p := range procs {
		inGroup := groups[p.Group] || (groups[p.Program] && !hasGroup[p.Program])
		if all || byName[p.Name] || inGroup {
			out = append(out, p)
		}
	}
	return out
}
