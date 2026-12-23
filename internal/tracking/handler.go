package tracking

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/metrics"
)

// RegisterRoutes mounts GET /api/orders/{id}/track (SSE) and registers its event schemas in OpenAPI.
func RegisterRoutes(
	router chi.Router,
	api huma.API,
	hub *Hub,
	orderSvc *orders.Service,
	authSvc *auth.Service,
	clk clock.Clock,
	m *metrics.Metrics,
	keepalive time.Duration,
) {
	if clk == nil {
		clk = clock.RealClock{}
	}
	if keepalive <= 0 {
		keepalive = 15 * time.Second
	}

	router.With(authSvc.Middleware(true)).Get("/api/orders/{id}/track", func(w http.ResponseWriter, r *http.Request) {
		p, apiErr := auth.MustPrincipal(r.Context())
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		orderID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid order id UUID", nil))
			return
		}
		allowed, exists, err := orderSvc.CanViewOrder(r.Context(), p, orderID)
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrInternal())
			return
		}
		if !exists {
			httpapi.WriteError(w, r, httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found"))
			return
		}
		if !allowed {
			httpapi.WriteError(w, r, httpapi.ErrForbidden(httpapi.CodeForbidden, "You do not have access to track this order"))
			return
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			httpapi.WriteError(w, r, httpapi.ErrInternal())
			return
		}
		// Critical: disable server WriteTimeout for long-lived SSE streams.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

		// Step 1: Subscribe to the hub FIRST, buffering events that arrive while loading the snapshot.
		client, ok := hub.Subscribe(orderID.String(), p.UserID.String())
		if !ok {
			httpapi.WriteError(w, r, httpapi.NewAPIError(http.StatusTooManyRequests, httpapi.CodeRateLimited, "Too many concurrent tracking streams", nil))
			return
		}
		defer hub.Unsubscribe(client)

		// Step 2: Load authoritative snapshot from Postgres + cached rider location.
		orderDTO, apiErr := orderSvc.LoadOrderDTO(r.Context(), orderID)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		_, _ = fmt.Fprintf(w, "retry: 3000\n\n")
		flusher.Flush()

		snap := SnapshotPayload{
			OrderID:        orderDTO.ID,
			Status:         orderDTO.Status,
			DispatchStatus: orderDTO.DispatchStatus,
			ServerTime:     clk.Now(),
		}
		if orderDTO.Rider != nil {
			snap.Rider = &RiderSnapshot{
				ID:  orderDTO.Rider.ID,
				Lat: orderDTO.Rider.Lat,
				Lng: orderDTO.Rider.Lng,
				At:  orderDTO.Rider.LastSeenAt,
			}
		}
		if orderDTO.ETA != nil {
			snap.ETA = &ETAResult{
				Seconds:    orderDTO.ETA.Seconds,
				At:         orderDTO.ETA.At,
				Phase:      orderDTO.ETA.Phase,
				DistanceM:  orderDTO.ETA.DistanceM,
				Confidence: orderDTO.ETA.Confidence,
			}
		}
		writeSSEEvent(w, EventSnapshot, "1", snap)
		flusher.Flush()

		// If the order is already terminal, send `end` immediately and close.
		if orders.IsTerminal(orderDTO.Status) {
			writeSSEEvent(w, EventEnd, "", EndPayload{OrderID: orderDTO.ID, Status: orderDTO.Status})
			flusher.Flush()
			return
		}

		ticker := time.NewTicker(keepalive)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-client.done:
				return
			case msg, ok := <-client.Events():
				if !ok {
					return
				}
				if m != nil && !msg.PublishedAt.IsZero() {
					m.SSEPublishToSendLag.Observe(time.Since(msg.PublishedAt).Seconds())
				}
				if msg.ID != "" {
					_, _ = fmt.Fprintf(w, "id: %s\n", msg.ID)
				}
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", msg.Event, msg.Data)
				flusher.Flush()
				if msg.Event == EventEnd {
					return
				}
			case <-ticker.C:
				_, _ = fmt.Fprintf(w, ": keepalive\n\n")
				flusher.Flush()
			}
		}
	})

	// Document the SSE endpoint and its event types in OpenAPI (/docs).
	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "orders-track-sse",
		Method:      http.MethodGet,
		Path:        "/api/orders/{id}/track",
		Summary:     "Live order tracking stream (Server-Sent Events)",
		Description: "Streams snapshot, status, location, eta, and end events. Authenticate via Authorization: Bearer or ?token=.",
		Tags:        []string{"Tracking"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
		Parameters: []*huma.Param{
			{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string", Format: "uuid"}},
			{Name: "token", In: "query", Required: false, Schema: &huma.Schema{Type: "string"}, Description: "Alternative JWT auth for EventSource clients"},
			{Name: "Last-Event-ID", In: "header", Required: false, Schema: &huma.Schema{Type: "string"}},
		},
		Responses: map[string]*huma.Response{
			"200": {
				Description: "SSE stream emitting snapshot, status, location, eta, and end events",
				Content: map[string]*huma.MediaType{
					"text/event-stream": {
						Schema: &huma.Schema{Type: "string"},
					},
				},
			},
			"401": {Description: "Unauthenticated"},
			"403": {Description: "Forbidden"},
			"404": {Description: "Order not found"},
		},
	})
}

func writeSSEEvent(w http.ResponseWriter, event, id string, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	if id != "" {
		_, _ = fmt.Fprintf(w, "id: %s\n", id)
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
}
