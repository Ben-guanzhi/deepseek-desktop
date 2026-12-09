package spike_b3

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// B3 slice: "bring your own endpoint" — verify the zero-distribution route
// has real product value. Three checks:
//  1. config → connect → one real inference succeeds against a mock endpoint;
//  2. disconnect → explicit degraded state (not silent failure);
//  3. no real credentials/weights needed (isolated httptest server).

func mockEndpoint(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/complete" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"text": "mock inference result (EXERCISE)"})
	}))
}

func TestBYOConnectAndInfer(t *testing.T) {
	srv := mockEndpoint(t)
	defer srv.Close()
	cfg := EndpointConfig{BaseURL: srv.URL, APIKey: "test-key", Model: "mock-model"}
	result, degraded := ConnectInfer(cfg, "hello", srv.Client())
	if degraded != nil {
		t.Fatalf("unexpected degraded: %+v", degraded)
	}
	if result == nil || result.Text != "mock inference result (EXERCISE)" {
		t.Fatalf("inference result mismatch: %+v", result)
	}
}

func TestBYODisconnectDegraded(t *testing.T) {
	// unreachable endpoint (closed server) → explicit degraded state
	srv := mockEndpoint(t)
	url := srv.URL
	srv.Close()
	cfg := EndpointConfig{BaseURL: url, Model: "mock-model"}
	client := &http.Client{Timeout: 2 * time.Second}
	result, degraded := ConnectInfer(cfg, "hello", client)
	if result != nil {
		t.Fatalf("expected degraded on unreachable endpoint, got result: %+v", result)
	}
	if degraded == nil || degraded.Reason == "" {
		t.Fatalf("degraded state missing")
	}
	if !contains(degraded.Reason, "unreachable") && !contains(degraded.Reason, "refused") {
		t.Fatalf("degraded reason should indicate connectivity: %q", degraded.Reason)
	}
}

func TestBYONotConfigured(t *testing.T) {
	result, degraded := ConnectInfer(EndpointConfig{}, "hello", nil)
	if result != nil {
		t.Fatalf("expected degraded on empty config")
	}
	if degraded == nil || !contains(degraded.Reason, "not configured") {
		t.Fatalf("degraded state should say endpoint not configured")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}