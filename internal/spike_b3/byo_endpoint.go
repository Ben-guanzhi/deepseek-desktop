package spike_b3

// B3 slice (Series 7): "bring your own endpoint" (BYO) — verify the
// zero-distribution route has real product value: config → connect →
// one real inference → disconnect → degraded state.
//
// EXPERIMENT ONLY - not wired into main. The mock endpoint simulates an
// OpenAI-compatible inference service (isolated httptest server, no real
// network, no real credentials).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// EndpointConfig is the user-supplied BYO inference endpoint configuration.
type EndpointConfig struct {
	BaseURL string
	APIKey  string // user-supplied; never logged
	Model   string
}

// InferenceResult is one inference round-trip result.
type InferenceResult struct {
	Text    string
	LatencyMS int64
	Err     error
}

// DegradedState describes what the product shows when the endpoint is
// unreachable: an explicit degraded message (not silent failure).
type DegradedState struct {
	Reason string
}

// ConnectInfer runs config → connect → one inference against the given
// base URL. Returns the inference result or a degraded state on failure.
// The HTTP client is injectable for tests (no real network in the spike).
func ConnectInfer(cfg EndpointConfig, prompt string, client *http.Client) (*InferenceResult, *DegradedState) {
	if cfg.BaseURL == "" {
		return nil, &DegradedState{Reason: "endpoint not configured"}
	}
	reqBody, _ := json.Marshal(map[string]any{
		"model":  cfg.Model,
		"prompt": prompt,
	})
	req, err := http.NewRequest("POST", cfg.BaseURL+"/v1/complete", strings.NewReader(string(reqBody)))
	if err != nil {
		return nil, &DegradedState{Reason: fmt.Sprintf("bad request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &DegradedState{Reason: fmt.Sprintf("endpoint unreachable: %v", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &DegradedState{Reason: fmt.Sprintf("endpoint returned %d", resp.StatusCode)}
	}
	var result struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, &DegradedState{Reason: fmt.Sprintf("bad response: %v", err)}
	}
	return &InferenceResult{Text: result.Text}, nil
}
