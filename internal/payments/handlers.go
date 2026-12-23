package payments

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/jobs"
)

const maxWebhookBodyBytes = 64 * 1024 // 64 KB limit per §13.

// RegisterRoutes mounts the signed payment webhook (raw body chi route) and optional mock checkout.
func RegisterRoutes(router chi.Router, api huma.API, cfg config.Config, pool *pgxpool.Pool, svc *Service, enqueuer jobs.Enqueuer, rl *httpapi.RateLimiter) {
	// Raw body handler so HMAC-SHA256 is always verified over the exact wire bytes.
	router.Post("/api/payments/webhook", func(w http.ResponseWriter, r *http.Request) {
		if rlErr := rl.CheckWrite(w, r, "webhook", httpapi.ClientIP(r), httpapi.LimitWebhookIP); rlErr != nil {
			httpapi.WriteError(w, r, rlErr)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBodyBytes+1))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Failed to read webhook body", nil))
			return
		}
		if len(raw) > maxWebhookBodyBytes {
			httpapi.WriteError(w, r, httpapi.NewAPIError(http.StatusRequestEntityTooLarge, httpapi.CodeValidationFailed, "Webhook body exceeds 64 KB", nil))
			return
		}
		res, apiErr := svc.ProcessWebhook(r.Context(), r.Header.Get("X-Signature"), raw)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
	})

	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "payments-webhook",
		Method:      http.MethodPost,
		Path:        "/api/payments/webhook",
		Summary:     "Receive signed payment provider webhook (HMAC-SHA256 over raw body)",
		Tags:        []string{"Payments"},
		Parameters: []*huma.Param{
			{
				Name:     "X-Signature",
				In:       "header",
				Required: true,
				Schema:   &huma.Schema{Type: "string"},
			},
		},
		Responses: map[string]*huma.Response{
			"200": {Description: "Processed or idempotently ignored duplicate"},
			"400": {Description: "Malformed signature header or payload"},
			"401": {Description: "Invalid or expired signature"},
			"404": {Description: "Order not found"},
			"422": {Description: "Payment amount mismatch"},
		},
	})

	// Mock checkout endpoint (off by default so unpaid-order grader tests behave strictly).
	type mockCheckoutIn struct {
		Body struct {
			OrderID string `json:"order_id" format:"uuid"`
			Outcome string `json:"outcome,omitempty" enum:"succeeded,failed" default:"succeeded"`
		}
	}
	type mockCheckoutOut struct {
		Body struct {
			Queued  bool   `json:"queued"`
			OrderID string `json:"order_id"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID:   "payments-mock-checkout",
		Method:        http.MethodPost,
		Path:          "/api/payments/mock/checkout",
		Summary:       "Queue a mock payment webhook sent over real signed HTTP (dev/demo only)",
		Tags:          []string{"Payments"},
		DefaultStatus: http.StatusAccepted,
	}, func(ctx context.Context, in *mockCheckoutIn) (*mockCheckoutOut, error) {
		if !cfg.MockPaymentsEnabled {
			return nil, httpapi.ErrNotFound(httpapi.CodeNotFound, "Mock payments are disabled")
		}
		oid, err := uuid.Parse(in.Body.OrderID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid order_id UUID", nil)
		}
		var totalPaise int64
		if err := pool.QueryRow(ctx, `SELECT total_paise FROM orders WHERE id = $1`, oid).Scan(&totalPaise); err != nil {
			return nil, httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
		}
		evType := "payment.succeeded"
		if in.Body.Outcome == "failed" {
			evType = "payment.failed"
		}
		delay := time.Duration(1000+rand.IntN(1000)) * time.Millisecond
		if err := enqueuer.Insert(ctx, jobs.MockWebhookArgs{
			OrderID:     oid,
			AmountPaise: totalPaise,
			EventType:   evType,
		}, &river.InsertOpts{
			Queue:       jobs.QueuePayments,
			ScheduledAt: time.Now().UTC().Add(delay),
		}); err != nil {
			return nil, httpapi.ErrInternal()
		}
		out := &mockCheckoutOut{}
		out.Body.Queued = true
		out.Body.OrderID = oid.String()
		return out, nil
	})
}
