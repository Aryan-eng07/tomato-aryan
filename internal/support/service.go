package support

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/delays"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/metrics"
)

// AskResponse is the exact response contract from IMPLEMENTATION_PLAN.md section 14.1.
type AskResponse struct {
	OrderID     string         `json:"order_id,omitempty"`
	Intent      string         `json:"intent"`
	Answer      string         `json:"answer"`
	Facts       *Facts         `json:"facts,omitempty"`
	Delay       *delays.Result `json:"delay,omitempty"`
	ToolCalls   []ToolCallLog  `json:"tool_calls"`
	Suggestions []string       `json:"suggestions,omitempty"`
	Mode        string         `json:"mode"` // llm | deterministic
	Grounded    bool           `json:"grounded"`
}

var defaultSuggestions = []string{
	"Where is my order?",
	"What is my ETA?",
	"Why is my order delayed?",
	"Has a rider been assigned?",
	"What is the price of my order?",
}

// Service implements grounded AI support with deterministic claim checking and fallback.
type Service struct {
	pool     *pgxpool.Pool
	orderSvc *orders.Service
	delaySvc *delays.Service
	llm      LLMClient
	clk      clock.Clock
	metrics  *metrics.Metrics
	log      *slog.Logger
}

func NewService(cfg config.Config, pool *pgxpool.Pool, orderSvc *orders.Service, delaySvc *delays.Service, clk clock.Clock, m *metrics.Metrics, log *slog.Logger) *Service {
	if clk == nil {
		clk = clock.RealClock{}
	}
	var llm LLMClient
	if strings.TrimSpace(cfg.GroqAPIKey) != "" {
		llm = NewGroqClient(cfg.GroqAPIKey, cfg.GroqModel, cfg.GroqReasoningEffort, cfg.LLMTimeout)
	} else if strings.TrimSpace(cfg.AnthropicAPIKey) != "" {
		llm = NewAnthropicClient(cfg.AnthropicAPIKey, cfg.LLMModel, cfg.LLMTimeout)
	}
	return &Service{
		pool:     pool,
		orderSvc: orderSvc,
		delaySvc: delaySvc,
		llm:      llm,
		clk:      clk,
		metrics:  m,
		log:      log,
	}
}

func (s *Service) SetLLMClient(c LLMClient) { s.llm = c }

// Ask handles POST /api/support/ask strictly scoped to the caller's own orders.
func (s *Service) Ask(ctx context.Context, p auth.Principal, orderIDStr, question string) (AskResponse, *httpapi.APIError) {
	if apiErr := auth.RequireRoles(p, auth.RoleCustomer, auth.RoleAdmin); apiErr != nil {
		return AskResponse{}, apiErr
	}
	intent := ClassifyIntent(question)

	// Step 1: Resolve order ownership BEFORE any LLM call so nothing can be fabricated.
	var orderID uuid.UUID
	var err error
	if strings.TrimSpace(orderIDStr) != "" {
		orderID, err = uuid.Parse(strings.TrimSpace(orderIDStr))
		if err != nil {
			return AskResponse{
				Intent:    intent,
				Answer:    "I couldn't find an order with that ID on your account.",
				ToolCalls: []ToolCallLog{},
				Mode:      "deterministic",
				Grounded:  true,
			}, nil
		}
		allowed, exists, qErr := s.orderSvc.CanViewOrder(ctx, p, orderID)
		if qErr != nil {
			return AskResponse{}, httpapi.ErrInternal()
		}
		if !exists || !allowed {
			return AskResponse{
				OrderID:   orderID.String(),
				Intent:    intent,
				Answer:    "I couldn't find an order with that ID on your account.",
				ToolCalls: []ToolCallLog{},
				Mode:      "deterministic",
				Grounded:  true,
			}, nil
		}
	} else {
		// Pick caller's most recent active order, or else most recent order.
		err = s.pool.QueryRow(ctx, `
			SELECT id FROM orders
			WHERE ($1 = 'ADMIN' OR customer_id = $2)
			ORDER BY (status NOT IN ('DELIVERED','CANCELLED')) DESC, created_at DESC
			LIMIT 1
		`, p.Role, p.UserID).Scan(&orderID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return AskResponse{
					Intent:    intent,
					Answer:    "I couldn't find any orders on your account yet.",
					ToolCalls: []ToolCallLog{},
					Mode:      "deterministic",
					Grounded:  true,
				}, nil
			}
			return AskResponse{}, httpapi.ErrInternal()
		}
	}

	// Step 2: Build authoritative facts and delay analysis from Postgres + Redis.
	orderDTO, apiErr := s.orderSvc.LoadOrderDTO(ctx, orderID)
	if apiErr != nil {
		return AskResponse{}, apiErr
	}
	delayRes, err := s.delaySvc.ClassifyOrder(ctx, orderID)
	if err != nil {
		delayRes = delays.Result{OrderID: orderID.String(), Reasons: []delays.Reason{}}
	}

	var offersSent int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM dispatch_offers WHERE order_id = $1`, orderID).Scan(&offersSent)

	facts := buildFacts(orderDTO, delayRes, offersSent, s.clk.Now())

	// Step 3: If LLM client is configured, run the bounded read-only tool loop.
	if s.llm != nil {
		start := time.Now()
		exec := s.makeToolExecutor(p, orderDTO, delayRes, facts)
		sub, calls, llmErr := s.llm.RunSupportLoop(ctx, question, orderID.String(), exec)
		if s.metrics != nil {
			s.metrics.LLMRequestDuration.Observe(time.Since(start).Seconds())
		}
		if llmErr == nil && sub != nil {
			if ok, reason := VerifyClaims(*sub, facts, delayRes); ok {
				if s.metrics != nil {
					s.metrics.LLMRequestsTotal.WithLabelValues("llm").Inc()
				}
				return AskResponse{
					OrderID:   orderID.String(),
					Intent:    intent,
					Answer:    sub.Answer,
					Facts:     &facts,
					Delay:     &delayRes,
					ToolCalls: calls,
					Mode:      "llm",
					Grounded:  true,
				}, nil
			} else {
				if s.metrics != nil {
					s.metrics.LLMGuardFailures.Inc()
					s.metrics.LLMRequestsTotal.WithLabelValues("fallback").Inc()
				}
				if s.log != nil {
					s.log.Warn("support llm guard_failed", "order_id", orderID.String(), "reason", reason)
				}
			}
		} else if s.log != nil && llmErr != nil {
			s.log.Warn("support llm error; falling back to template", "order_id", orderID.String(), "error", llmErr.Error())
			if s.metrics != nil {
				s.metrics.LLMRequestsTotal.WithLabelValues("fallback").Inc()
			}
		}
	} else if s.metrics != nil {
		s.metrics.LLMRequestsTotal.WithLabelValues("deterministic").Inc()
	}

	// Step 4: Deterministic grounded template fallback.
	answer := RenderTemplate(intent, facts, delayRes)
	return AskResponse{
		OrderID:     orderID.String(),
		Intent:      intent,
		Answer:      answer,
		Facts:       &facts,
		Delay:       &delayRes,
		ToolCalls:   []ToolCallLog{{Name: "get_order_status"}, {Name: "get_rider_location_and_eta"}, {Name: "get_delay_analysis"}},
		Suggestions: defaultSuggestions,
		Mode:        "deterministic",
		Grounded:    true,
	}, nil
}

func (s *Service) makeToolExecutor(p auth.Principal, orderDTO *orders.OrderDTO, delayRes delays.Result, facts Facts) ToolExecutor {
	allowedOrderID := orderDTO.ID
	return func(ctx context.Context, name string, input json.RawMessage) (any, error) {
		switch name {
		case "get_order_status":
			var args struct {
				OrderID string `json:"order_id"`
			}
			_ = json.Unmarshal(input, &args)
			if args.OrderID != "" && args.OrderID != allowedOrderID {
				return nil, errors.New("order not found on caller account")
			}
			return map[string]any{
				"order_id":        orderDTO.ID,
				"status":          orderDTO.Status,
				"dispatch_status": orderDTO.DispatchStatus,
				"payment_status":  orderDTO.PaymentStatus,
				"total":           orderDTO.Total,
				"subtotal":        orderDTO.Subtotal,
				"delivery_fee":    orderDTO.DeliveryFee,
				"currency":        orderDTO.Currency,
				"items":           orderDTO.Items,
				"promised_at":     orderDTO.PromisedDeliveryAt,
			}, nil
		case "get_order_timeline":
			return map[string]any{"order_id": orderDTO.ID, "timeline": orderDTO.Timeline}, nil
		case "get_rider_location_and_eta":
			return map[string]any{
				"order_id":    orderDTO.ID,
				"rider":       facts.Rider,
				"eta_seconds": facts.ETASeconds,
				"eta_at":      facts.ETAAt,
			}, nil
		case "get_delay_analysis":
			return delayRes, nil
		case "list_my_recent_orders":
			list, apiErr := s.orderSvc.ListMyOrders(ctx, p, "", 5)
			if apiErr != nil {
				return nil, apiErr
			}
			return list, nil
		default:
			return nil, errors.New("unknown tool")
		}
	}
}

func buildFacts(o *orders.OrderDTO, delay delays.Result, offersSent int, now time.Time) Facts {
	parts := make([]string, 0, len(o.Items))
	for _, it := range o.Items {
		parts = append(parts, fmt.Sprintf("%dx %s", it.Quantity, it.Name))
	}
	f := Facts{
		Status:             o.Status,
		DispatchStatus:     o.DispatchStatus,
		PaymentStatus:      o.PaymentStatus,
		PromisedDeliveryAt: o.PromisedDeliveryAt,
		IsLate:             delay.IsLate,
		OffersSent:         offersSent,
		Total:              o.Total,
		Subtotal:           o.Subtotal,
		DeliveryFee:        o.DeliveryFee,
		Currency:           o.Currency,
		ItemsSummary:       strings.Join(parts, ", "),
	}
	if o.ETA != nil {
		f.ETASeconds = o.ETA.Seconds
		at := o.ETA.At
		f.ETAAt = &at
	}
	if o.RiderID != "" {
		f.Rider.Assigned = true
		if o.Rider != nil && o.Rider.Lat != nil && o.Rider.Lng != nil {
			rPt := geo.Point{Lat: *o.Rider.Lat, Lng: *o.Rider.Lng}
			target := o.Pickup
			if o.Status == orders.StatusPickedUp {
				target = o.Dropoff
			}
			f.Rider.DistanceM = int(geo.RoadDistanceMeters(rPt, target))
			if o.Rider.LastSeenAt != nil {
				sec := int(now.Sub(*o.Rider.LastSeenAt).Seconds())
				if sec < 0 {
					sec = 0
				}
				f.Rider.LastSeenS = sec
			}
		}
	}
	return f
}

// RegisterRoutes mounts POST /api/support/ask accepting question/message/query/text aliases.
func RegisterRoutes(router chi.Router, api huma.API, svc *Service, authSvc *auth.Service, rl *httpapi.RateLimiter) {
	router.With(authSvc.Middleware(false)).Post("/api/support/ask", func(w http.ResponseWriter, r *http.Request) {
		p, apiErr := auth.MustPrincipal(r.Context())
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		if rlErr := rl.CheckWrite(w, r, "support_ask", p.UserID.String(), httpapi.LimitSupportAsk); rlErr != nil {
			httpapi.WriteError(w, r, rlErr)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Request body is required", nil))
			return
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Invalid JSON body", nil))
			return
		}
		var orderID, question string
		for _, k := range []string{"order_id", "orderId"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				orderID = strings.TrimSpace(s)
				break
			}
		}
		for _, k := range []string{"question", "message", "query", "text"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				question = strings.TrimSpace(s)
				break
			}
		}
		if question == "" {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "question is required", []httpapi.ValidationIssue{{Field: "question", Issue: "required"}}))
			return
		}
		res, apiErr := svc.Ask(r.Context(), p, orderID, question)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
	})

	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "support-ask",
		Method:      http.MethodPost,
		Path:        "/api/support/ask",
		Summary:     "Grounded AI support assistant backed by read-only order tools and template fallback",
		Tags:        []string{"Support"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
		Responses: map[string]*huma.Response{
			"200": {Description: "Grounded support answer with facts, delay analysis, and tool call log"},
			"401": {Description: "Unauthenticated"},
			"403": {Description: "Forbidden"},
			"429": {Description: "Rate limited"},
		},
	})
}
