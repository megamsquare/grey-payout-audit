package payout

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// ErrRejected means the provider definitely did not take the payout.
// After any other error the payout may still have gone through.
var ErrRejected = errors.New("payout rejected")

var client = &http.Client{Timeout: 10 * time.Second}

type PayoutRequest struct {
	Reference     string  `json:"reference"`
	Amount        float64 `json:"amount"`
	Currency      string  `json:"currency"`
	AccountNumber string  `json:"accountNumber"`
}

type PayoutResponse struct {
	ProviderRef string `json:"providerRef"`
	Status      string `json:"status"`
}

func SendPayout(req PayoutRequest) (*PayoutResponse, error) {
	baseURL := os.Getenv("PAYOUT_PROVIDER_URL")
	if baseURL == "" {
		baseURL = "http://localhost:4005"
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("SendPayout: encode request: %w", err)
	}

	resp, err := client.Post(baseURL+"/v1/payouts", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("SendPayout: call provider: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if isRejection(resp.StatusCode) {
			return nil, fmt.Errorf("SendPayout: %w (%d): %s", ErrRejected, resp.StatusCode, string(raw))
		}
		return nil, fmt.Errorf("SendPayout: provider failed (%d): %s", resp.StatusCode, string(raw))
	}

	var out PayoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("SendPayout: decode reply: %w", err)
	}
	return &out, nil
}

// A request timeout (408) or duplicate reference (409) does not prove the payout was refused.
func isRejection(status int) bool {
	return status >= 400 && status < 500 &&
		status != http.StatusRequestTimeout && status != http.StatusConflict
}
