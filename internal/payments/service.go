package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/db"
	"github.com/tomato-live/tomato/internal/platform/metrics"
)

// WebhookPayload is decoded with json.Number so monetary values never suffer float rounding.
type WebhookPayload struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		OrderID string      `json:"order_id"`
		Amount  json.Number `json:"amount"`
	} `json:"data"`
}

// WebhookResult is returned on HTTP 200.
type WebhookResult struct {
	Received  bool `json:"received"`
	Duplicate bool `json:"duplicate"`
}

// Service verifies and applies payment webhooks idempotently.
type Service struct {
	cfg     config.Config
	pool    *pgxpool.Pool
	clk     clock.Clock
	pub     orders.EventPublisher
	metrics *metrics.Metrics
	log     *slog.Logger
}

func NewService(cfg config.Config, pool *pgxpool.Pool, clk clock.Clock, m *metrics.Metrics, log *slog.Logger) *Service {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &Service{
		cfg:     cfg,
		pool:    pool,
		clk:     clk,
		metrics: m,
		log:     log,
	}
}

func (s *Service) SetPublisher(p orders.EventPublisher) { s.pub = p }

// ProcessWebhook runs the exact pipeline from IMPLEMENTATION_PLAN.md section 13.
func (s *Service) ProcessWebhook(ctx context.Context, sigHeader string, rawBody []byte) (WebhookResult, *httpapi.APIError) {
	now := s.clk.Now()

	// Steps 2–4: Header parse, ±tolerance window check, constant-time HMAC over raw bytes.
	sigTS, apiErr := VerifySignature(sigHeader, s.cfg.PaymentWebhookSecret, rawBody, now, s.cfg.WebhookTolerance)
	if apiErr != nil {
		s.recordMetric("SIGNATURE_REJECTED")
		return WebhookResult{}, apiErr
	}

	// Step 5: Decode and validate payload strictly using json.Number.
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.UseNumber()
	var payload WebhookPayload
	if err := dec.Decode(&payload); err != nil {
		return WebhookResult{}, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Invalid webhook JSON payload", nil)
	}
	eventID := strings.TrimSpace(payload.ID)
	eventType := strings.TrimSpace(payload.Type)
	if eventID == "" || eventType == "" {
		return WebhookResult{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "webhook id and type are required", nil)
	}

	var orderID uuid.UUID
	var amountPaise int64
	if eventType == "payment.succeeded" || eventType == "payment.failed" {
		oid, err := uuid.Parse(strings.TrimSpace(payload.Data.OrderID))
		if err != nil {
			return WebhookResult{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "data.order_id must be a valid UUID", nil)
		}
		orderID = oid
		if eventType == "payment.succeeded" {
			amt, err := httpapi.ParseRupeesToPaise(payload.Data.Amount.String())
			if err != nil {
				return WebhookResult{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, fmt.Sprintf("invalid data.amount: %v", err), nil)
			}
			amountPaise = amt
		}
	}

	var result WebhookResult
	var outcome string
	var deferredAPIError *httpapi.APIError

	// Step 6: Atomic DB transaction.
	txErr := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		var orderIDArg any
		if orderID != uuid.Nil {
			orderIDArg = orderID
		}
		var inserted int
		err := tx.QueryRow(ctx, `
			INSERT INTO webhook_events (event_id, type, order_id, outcome, signature_t, payload)
			VALUES ($1, $2, $3, 'PROCESSING', $4, $5::jsonb)
			ON CONFLICT (event_id) DO NOTHING
			RETURNING 1
		`, eventID, eventType, orderIDArg, sigTS, rawBody).Scan(&inserted)
		if errors.Is(err, pgx.ErrNoRows) {
			outcome = "DUPLICATE"
			if s.cfg.WebhookDuplicateStatus == http.StatusConflict {
				deferredAPIError = httpapi.ErrConflict("DUPLICATE_WEBHOOK", "Webhook event was already processed", map[string]any{"event_id": eventID})
				return nil
			}
			result = WebhookResult{Received: true, Duplicate: true}
			return nil
		}
		if err != nil {
			return err
		}

		switch eventType {
		case "payment.succeeded":
			// Lock order row.
			var status, payStatus string
			var totalPaise int64
			err = tx.QueryRow(ctx, `
				SELECT status, payment_status, total_paise
				FROM orders WHERE id = $1 FOR UPDATE
			`, orderID).Scan(&status, &payStatus, &totalPaise)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					// Roll back so webhook_events does not suppress a legitimate retry.
					return httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
				}
				return err
			}

			// Amount check.
			if amountPaise != totalPaise {
				outcome = "AMOUNT_MISMATCH"
				if _, err := tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID); err != nil {
					return err
				}
				// Commit the recorded mismatch event, then return 422.
				deferredAPIError = httpapi.ErrUnprocessable(
					httpapi.CodeAmountMismatch,
					"Webhook payment amount does not match order total",
					map[string]any{
						"expected": httpapi.PaiseToRupees(totalPaise),
						"received": httpapi.PaiseToRupees(amountPaise),
					},
				)
				return nil
			}

			// Already paid by a different event id.
			if payStatus == orders.PayPaid || payStatus == orders.PayRefundPending {
				outcome = "ALREADY_PAID"
				if _, err := tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID); err != nil {
					return err
				}
				result = WebhookResult{Received: true, Duplicate: false}
				return nil
			}

			// Payment arrived after cancellation -> record for refund.
			if status == orders.StatusCancelled {
				outcome = "ORDER_CANCELLED"
				if _, err := tx.Exec(ctx, `
					INSERT INTO payments (order_id, provider_event_id, amount_paise, status)
					VALUES ($1, $2, $3, 'REFUND_PENDING')
				`, orderID, eventID, amountPaise); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE orders SET payment_status = 'REFUND_PENDING', paid_at = now(), updated_at = now() WHERE id = $1`, orderID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID); err != nil {
					return err
				}
				result = WebhookResult{Received: true, Duplicate: false}
				return nil
			}

			// Normal path: insert payment SUCCEEDED (partial unique index enforces 1 per order).
			if _, err := tx.Exec(ctx, `
				INSERT INTO payments (order_id, provider_event_id, amount_paise, status)
				VALUES ($1, $2, $3, 'SUCCEEDED')
			`, orderID, eventID, amountPaise); err != nil {
				if db.IsUniqueViolation(err) {
					outcome = "ALREADY_PAID"
					_, _ = tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID)
					result = WebhookResult{Received: true, Duplicate: false}
					return nil
				}
				return err
			}

			if _, err := tx.Exec(ctx, `
				INSERT INTO order_events (order_id, kind, actor_role, data)
				VALUES ($1, 'PAYMENT_RECEIVED', 'system:payments', $2::jsonb)
			`, orderID, fmt.Sprintf(`{"event_id":%q,"amount_paise":%d}`, eventID, amountPaise)); err != nil {
				return err
			}

			autoAccepted := false
			if s.cfg.AutoAcceptOnPayment && status == orders.StatusPlaced {
				if _, err := tx.Exec(ctx, `
					UPDATE orders
					SET payment_status = 'PAID', paid_at = now(),
						status = 'ACCEPTED', accepted_at = now(),
						updated_at = now(), version = version + 1
					WHERE id = $1 AND status = 'PLACED'
				`, orderID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO order_events (order_id, kind, from_status, to_status, actor_role, data)
					VALUES ($1, 'STATUS_CHANGED', 'PLACED', 'ACCEPTED', 'system:payments', '{}'::jsonb)
				`, orderID); err != nil {
					return err
				}
				autoAccepted = true
			} else {
				if _, err := tx.Exec(ctx, `
					UPDATE orders
					SET payment_status = 'PAID', paid_at = now(), updated_at = now(), version = version + 1
					WHERE id = $1
				`, orderID); err != nil {
					return err
				}
			}

			outcome = "APPLIED"
			if _, err := tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID); err != nil {
				return err
			}

			if s.pub != nil && autoAccepted {
				oid := orderID
				tx.AfterCommit(func(postCtx context.Context) {
					s.pub.SyncOrderTrack(postCtx, oid)
					s.pub.PublishStatusChanged(postCtx, oid, orders.StatusPlaced, orders.StatusAccepted, "system:payments", now)
				})
			}
			result = WebhookResult{Received: true, Duplicate: false}
			return nil

		case "payment.failed":
			var status, payStatus string
			err = tx.QueryRow(ctx, `
				SELECT status, payment_status FROM orders WHERE id = $1 FOR UPDATE
			`, orderID).Scan(&status, &payStatus)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
				}
				return err
			}
			if payStatus == orders.PayPending {
				_, _ = tx.Exec(ctx, `UPDATE orders SET payment_status = 'FAILED', updated_at = now() WHERE id = $1`, orderID)
				var amt int64 = 1
				if parsed, err := httpapi.ParseRupeesToPaise(payload.Data.Amount.String()); err == nil {
					amt = parsed
				}
				_, _ = tx.Exec(ctx, `
					INSERT INTO payments (order_id, provider_event_id, amount_paise, status)
					VALUES ($1, $2, $3, 'FAILED')
				`, orderID, eventID, amt)
			}
			outcome = "PAYMENT_FAILED"
			if _, err := tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID); err != nil {
				return err
			}
			result = WebhookResult{Received: true, Duplicate: false}
			return nil

		default:
			outcome = "IGNORED_TYPE"
			if _, err := tx.Exec(ctx, `UPDATE webhook_events SET outcome = $1 WHERE event_id = $2`, outcome, eventID); err != nil {
				return err
			}
			result = WebhookResult{Received: true, Duplicate: false}
			return nil
		}
	})

	if txErr != nil {
		s.recordMetric("ERROR")
		return WebhookResult{}, httpapi.FromErr(ctx, txErr)
	}
	s.recordMetric(outcome)
	if s.log != nil {
		s.log.Info("payment webhook processed",
			"event_id", eventID,
			"type", eventType,
			"order_id", orderID.String(),
			"outcome", outcome,
		)
	}
	if deferredAPIError != nil {
		return WebhookResult{}, deferredAPIError
	}
	return result, nil
}

func (s *Service) recordMetric(outcome string) {
	if s.metrics != nil {
		s.metrics.WebhooksByOutcome.WithLabelValues(outcome).Inc()
	}
}
