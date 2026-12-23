package riders

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/platform/geo"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
)

// OfferDTO represents a pending or active dispatch offer returned to the rider.
type OfferDTO struct {
	OfferID           string     `json:"offer_id"`
	OrderID           string     `json:"order_id"`
	Status            string     `json:"status"`
	Round             int        `json:"round"`
	RestaurantName    string     `json:"restaurant_name,omitempty"`
	Pickup            *geo.Point `json:"pickup,omitempty"`
	Dropoff           *geo.Point `json:"dropoff,omitempty"`
	PickupDistanceM   int        `json:"pickup_distance_m"`
	PickupETAS        int        `json:"pickup_eta_s"`
	DeliveryDistanceM int        `json:"delivery_distance_m"`
	DeliveryETAS      int        `json:"delivery_eta_s"`
	TotalDistanceM    int        `json:"total_distance_m"`
	TotalETAS         int        `json:"total_eta_s"`
	RatePerKM         float64    `json:"rate_per_km"`
	DeliveryPrice     float64    `json:"delivery_price"`
	BatchWithOrderID  string     `json:"batch_with_order_id,omitempty"`
	SurgeLevel        string     `json:"surge_level,omitempty"`
	Stops             []any      `json:"stops,omitempty"`
	ExpiresAt         time.Time  `json:"expires_at"`
	CreatedAt         time.Time  `json:"created_at"`
}

// AcceptOfferResult is the response of POST /api/riders/:id/offers/:offerId/accept.
type AcceptOfferResult struct {
	OfferID string           `json:"offer_id"`
	OrderID string           `json:"order_id"`
	Status  string           `json:"status"`
	Order   *orders.OrderDTO `json:"order"`
}

// RiderEarningsSummaryDTO holds aggregate ride count, distance, and earnings metrics for a rider.
type RiderEarningsSummaryDTO struct {
	RiderID        string  `json:"rider_id"`
	TotalRides     int     `json:"total_rides"`
	CompletedRides int     `json:"completed_rides"`
	ActiveRides    int     `json:"active_rides"`
	CancelledRides int     `json:"cancelled_rides"`
	Rides24H       int     `json:"rides_24h"`
	Distance24HM   int     `json:"distance_24h_m"`
	TotalDistanceM int     `json:"total_distance_m"`
	RatePerKM      float64 `json:"rate_per_km"`
	Earnings24H    float64 `json:"earnings_24h"`
	TotalEarnings  float64 `json:"total_earnings"`
}

// OfferService is implemented by internal/dispatch.Service.
type OfferService interface {
	ListRiderOffers(ctx context.Context, riderID uuid.UUID) ([]OfferDTO, *httpapi.APIError)
	AcceptOffer(ctx context.Context, riderID, offerID uuid.UUID) (*AcceptOfferResult, *httpapi.APIError)
	RejectOffer(ctx context.Context, riderID, offerID uuid.UUID) *httpapi.APIError
	GetRiderSummary(ctx context.Context, riderID uuid.UUID) (*RiderEarningsSummaryDTO, *httpapi.APIError)
}

// RegisterRoutes mounts all rider location, offers, and optional offer-stream endpoints.
func RegisterRoutes(router chi.Router, api huma.API, locSvc *LocationService, offerSvc OfferService, rdb *goredis.Client, authSvc *auth.Service, rl *httpapi.RateLimiter) {
	// POST /api/riders/{id}/location — hot path, lenient coordinates, Redis Lua only.
	router.With(authSvc.Middleware(false)).Post("/api/riders/{id}/location", func(w http.ResponseWriter, r *http.Request) {
		p, apiErr := auth.MustPrincipal(r.Context())
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		riderID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid rider id UUID", nil))
			return
		}
		if p.Role != auth.RoleRider || p.UserID != riderID {
			httpapi.WriteError(w, r, httpapi.ErrForbidden(httpapi.CodeForbidden, "Rider token must match :id"))
			return
		}
		if rlErr := rl.CheckWrite(w, r, "rider_location", riderID.String(), httpapi.LimitRiderLocation); rlErr != nil {
			httpapi.WriteError(w, r, rlErr)
			return
		}

		raw, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Failed to read request body", nil))
			return
		}
		lp, apiErr := ParseLenientLocation(raw)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		res, err := locSvc.Ingest(r.Context(), riderID, lp)
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrInternal())
			return
		}
		httpapi.WriteJSON(w, http.StatusAccepted, res)
	})

	// GET /api/riders/{id}/summary
	type riderSummaryIn struct {
		ID            string `path:"id" doc:"Rider UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type riderSummaryOut struct {
		Body *RiderEarningsSummaryDTO
	}
	huma.Register(api, huma.Operation{
		OperationID: "riders-summary",
		Method:      http.MethodGet,
		Path:        "/api/riders/{id}/summary",
		Summary:     "Ride counts, 24h/total distance travelled, and dynamic earnings summary for a rider",
		Tags:        []string{"Riders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *riderSummaryIn) (*riderSummaryOut, error) {
		p, apiErr := verifyHeader(authSvc, in.Authorization)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid rider id UUID", nil)
		}
		if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRider && p.UserID == rid) {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Cannot view another rider's summary")
		}
		sum, apiErr := offerSvc.GetRiderSummary(ctx, rid)
		if apiErr != nil {
			return nil, apiErr
		}
		return &riderSummaryOut{Body: sum}, nil
	})

	// GET /api/riders/{id}/offers
	type listOffersIn struct {
		ID            string `path:"id" doc:"Rider UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type listOffersOut struct {
		Body struct {
			Offers []OfferDTO `json:"offers"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "riders-list-offers",
		Method:      http.MethodGet,
		Path:        "/api/riders/{id}/offers",
		Summary:     "List pending dispatch offers for a rider",
		Tags:        []string{"Riders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *listOffersIn) (*listOffersOut, error) {
		p, apiErr := verifyHeader(authSvc, in.Authorization)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid rider id UUID", nil)
		}
		if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRider && p.UserID == rid) {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Cannot view another rider's offers")
		}
		offers, apiErr := offerSvc.ListRiderOffers(ctx, rid)
		if apiErr != nil {
			return nil, apiErr
		}
		out := &listOffersOut{}
		out.Body.Offers = offers
		return out, nil
	})

	// POST /api/riders/{id}/offers/{offerId}/accept
	type offerActionIn struct {
		ID            string `path:"id" doc:"Rider UUID"`
		OfferID       string `path:"offerId" doc:"Offer UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type acceptOfferOut struct {
		Body *AcceptOfferResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "riders-accept-offer",
		Method:      http.MethodPost,
		Path:        "/api/riders/{id}/offers/{offerId}/accept",
		Summary:     "Accept a pending dispatch offer (DB-clock deadline enforced)",
		Tags:        []string{"Riders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *offerActionIn) (*acceptOfferOut, error) {
		p, apiErr := verifyHeader(authSvc, in.Authorization)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid rider id UUID", nil)
		}
		oid, err := uuid.Parse(in.OfferID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid offer id UUID", nil)
		}
		if p.Role != auth.RoleRider || p.UserID != rid {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Rider token must match :id")
		}
		res, apiErr := offerSvc.AcceptOffer(ctx, rid, oid)
		if apiErr != nil {
			return nil, apiErr
		}
		return &acceptOfferOut{Body: res}, nil
	})

	// POST /api/riders/{id}/offers/{offerId}/reject
	type rejectOfferOut struct {
		Body struct {
			OfferID string `json:"offer_id"`
			Status  string `json:"status"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "riders-reject-offer",
		Method:      http.MethodPost,
		Path:        "/api/riders/{id}/offers/{offerId}/reject",
		Summary:     "Reject a pending dispatch offer and trigger immediate re-dispatch",
		Tags:        []string{"Riders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *offerActionIn) (*rejectOfferOut, error) {
		p, apiErr := verifyHeader(authSvc, in.Authorization)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid rider id UUID", nil)
		}
		oid, err := uuid.Parse(in.OfferID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid offer id UUID", nil)
		}
		if p.Role != auth.RoleRider || p.UserID != rid {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Rider token must match :id")
		}
		if apiErr := offerSvc.RejectOffer(ctx, rid, oid); apiErr != nil {
			return nil, apiErr
		}
		out := &rejectOfferOut{}
		out.Body.OfferID = oid.String()
		out.Body.Status = "REJECTED"
		return out, nil
	})

	// GET /api/riders/{id}/stream — optional SSE push of new offers for rider apps.
	router.With(authSvc.Middleware(true)).Get("/api/riders/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		p, apiErr := auth.MustPrincipal(r.Context())
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		rid, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid rider id UUID", nil))
			return
		}
		if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRider && p.UserID == rid) {
			httpapi.WriteError(w, r, httpapi.ErrForbidden(httpapi.CodeForbidden, "Forbidden"))
			return
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			httpapi.WriteError(w, r, httpapi.ErrInternal())
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "retry: 3000\n\n")
		flusher.Flush()

		sub := rdb.Subscribe(r.Context(), rds.ChannelRider(rid.String()))
		defer sub.Close()
		ch := sub.Channel()

		// Send current pending offers as initial snapshot.
		if current, err := offerSvc.ListRiderOffers(r.Context(), rid); err == nil {
			if b, mErr := json.Marshal(map[string]any{"offers": current}); mErr == nil {
				_, _ = fmt.Fprintf(w, "event: offers\ndata: %s\n\n", b)
				flusher.Flush()
			}
		}

		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				_, _ = fmt.Fprintf(w, "event: offer\ndata: %s\n\n", msg.Payload)
				flusher.Flush()
			case <-ticker.C:
				_, _ = fmt.Fprintf(w, ": keepalive\n\n")
				flusher.Flush()
			}
		}
	})

	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "riders-update-location",
		Method:      http.MethodPost,
		Path:        "/api/riders/{id}/location",
		Summary:     "Ingest rider GPS ping directly into Redis GEO (zero Postgres writes)",
		Tags:        []string{"Riders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
		Parameters: []*huma.Param{
			{
				Name:     "id",
				In:       "path",
				Required: true,
				Schema:   &huma.Schema{Type: "string", Format: "uuid"},
			},
		},
		Responses: map[string]*huma.Response{
			"202": {Description: "Location accepted"},
			"400": {Description: "Invalid coordinates"},
			"403": {Description: "Rider token does not match :id"},
			"429": {Description: "Rate limited"},
		},
	})
}

func verifyHeader(authSvc *auth.Service, hdr string) (auth.Principal, *httpapi.APIError) {
	raw := strings.TrimSpace(hdr)
	if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
		raw = strings.TrimSpace(raw[7:])
	}
	return authSvc.VerifyToken(raw)
}
