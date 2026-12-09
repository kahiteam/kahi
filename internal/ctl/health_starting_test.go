package ctl

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A 503 STARTING error body is reported as the daemon's message, not as an
// empty status (#317).
func TestHealthReportsErrorBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"daemon is starting","code":"STARTING"}`))
	}))
	defer ts.Close()
	status, err := testClient(ts).Health()
	if err == nil || err.Error() != "daemon is starting" || status != "" {
		t.Fatalf("Health() = %q, %v; want the daemon's error", status, err)
	}
}
