package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/jobs"
)

// MockWebhookWorker delivers a real HMAC-signed webhook HTTP request back to our own API.
type MockWebhookWorker struct {
	river.WorkerDefaults[jobs.MockWebhookArgs]
	cfg    config.Config
	client *http.Client
}

func NewMockWebhookWorker(cfg config.Config) *MockWebhookWorker {
	return &MockWebhookWorker{
		cfg:    cfg,
		client: &http.Client{Timeout: 5 * time.Second},
	}
}

func (w *MockWebhookWorker) Work(ctx context.Context, job *river.Job[jobs.MockWebhookArgs]) error {
	payload := map[string]any{
		"id":   "evt_mock_" + uuid.NewString(),
		"type": job.Args.EventType,
		"data": map[string]any{
			"order_id": job.Args.OrderID.String(),
			"amount":   httpapi.PaiseToRupees(job.Args.AmountPaise),
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ts := time.Now().UTC().Unix()
	sigHeader := FormatSignatureHeader(w.cfg.PaymentWebhookSecret, ts, raw)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.PublicBaseURL+"/api/payments/webhook", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", sigHeader)

	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("mock webhook POST failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("mock webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}
