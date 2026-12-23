package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/delays"
	"github.com/tomato-live/tomato/internal/dispatch"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/metrics"
	"github.com/tomato-live/tomato/internal/riders"
)

// RegisterRoutes mounts admin-only observability and operations endpoints.
func RegisterRoutes(
	api huma.API,
	pool *pgxpool.Pool,
	authSvc *auth.Service,
	locSvc *riders.LocationService,
	dispatchSvc *dispatch.Service,
	surgeSvc *dispatch.SurgeService,
	m *metrics.Metrics,
) {
	type authIn struct {
		Authorization string `header:"Authorization" doc:"Admin Bearer JWT"`
	}

	// GET /api/ops/invariants
	type invOut struct {
		Body InvariantReport
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-invariants",
		Method:      http.MethodGet,
		Path:        "/api/ops/invariants",
		Summary:     "Check all 6 live database correctness invariants (I1–I6)",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *authIn) (*invOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		rep, err := CheckInvariants(ctx, pool, m)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		return &invOut{Body: rep}, nil
	})

	// GET /api/ops/delays?window=1h
	type delaysIn struct {
		Window        string `query:"window" default:"1h"`
		Authorization string `header:"Authorization" doc:"Admin Bearer JWT"`
	}
	type delaysOut struct {
		Body struct {
			Summary map[string]int  `json:"summary"`
			Orders  []delays.Result `json:"orders"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-delays",
		Method:      http.MethodGet,
		Path:        "/api/ops/delays",
		Summary:     "List delay classifications and reason counts",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *delaysIn) (*delaysOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		dur, err := time.ParseDuration(in.Window)
		if err != nil || dur <= 0 {
			dur = time.Hour
		}
		since := time.Now().UTC().Add(-dur)

		rows, err := pool.Query(ctx, `
			SELECT order_id, is_late, at_risk, minutes_late, primary_reason, reasons, classified_at
			FROM order_delays
			WHERE classified_at >= $1 AND (is_late = true OR at_risk = true OR primary_reason IS NOT NULL)
			ORDER BY minutes_late DESC, classified_at DESC
			LIMIT 200
		`, since)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		defer rows.Close()

		summary := make(map[string]int)
		list := make([]delays.Result, 0)
		for rows.Next() {
			var res delays.Result
			var rawReasons []byte
			if rows.Scan(&res.OrderID, &res.IsLate, &res.AtRisk, &res.MinutesLate, &res.PrimaryReason, &rawReasons, &res.ClassifiedAt) == nil {
				_ = json.Unmarshal(rawReasons, &res.Reasons)
				if res.PrimaryReason != nil {
					summary[*res.PrimaryReason]++
				}
				list = append(list, res)
			}
		}
		out := &delaysOut{}
		out.Body.Summary = summary
		out.Body.Orders = list
		return out, nil
	})

	// GET /api/ops/customers
	type customerRow struct {
		ID              string    `json:"id"`
		DisplayName     string    `json:"display_name"`
		Email           string    `json:"email,omitempty"`
		TotalOrders     int       `json:"total_orders"`
		ActiveOrders    int       `json:"active_orders"`
		DeliveredOrders int       `json:"delivered_orders"`
		CancelledOrders int       `json:"cancelled_orders"`
		TotalSpent      float64   `json:"total_spent"`
		CreatedAt       time.Time `json:"created_at"`
	}
	type customersOut struct {
		Body struct {
			Customers []customerRow `json:"customers"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-customers",
		Method:      http.MethodGet,
		Path:        "/api/ops/customers",
		Summary:     "List customers with aggregate order counts and spend summary",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *authIn) (*customersOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		rows, err := pool.Query(ctx, `
			SELECT u.id, u.display_name, u.email, u.created_at,
			       COUNT(o.id) AS total_orders,
			       COUNT(o.id) FILTER (WHERE o.status NOT IN ('DELIVERED','CANCELLED')) AS active_orders,
			       COUNT(o.id) FILTER (WHERE o.status = 'DELIVERED') AS delivered_orders,
			       COUNT(o.id) FILTER (WHERE o.status = 'CANCELLED') AS cancelled_orders,
			       COALESCE(SUM(o.total_paise) FILTER (WHERE o.status <> 'CANCELLED'), 0) AS total_spent_paise
			FROM users u
			JOIN customers c ON c.id = u.id
			LEFT JOIN orders o ON o.customer_id = u.id
			GROUP BY u.id, u.display_name, u.email, u.created_at
			ORDER BY u.created_at DESC
			LIMIT 500
		`)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		defer rows.Close()

		list := make([]customerRow, 0)
		for rows.Next() {
			var id uuid.UUID
			var email *string
			var spentPaise int64
			var r customerRow
			if err := rows.Scan(&id, &r.DisplayName, &email, &r.CreatedAt, &r.TotalOrders, &r.ActiveOrders, &r.DeliveredOrders, &r.CancelledOrders, &spentPaise); err == nil {
				r.ID = id.String()
				if email != nil {
					r.Email = *email
				}
				r.TotalSpent = httpapi.PaiseToRupees(spentPaise)
				list = append(list, r)
			}
		}
		out := &customersOut{}
		out.Body.Customers = list
		return out, nil
	})

	// GET /api/ops/riders
	type riderRow struct {
		ID         string     `json:"id"`
		Capacity   int        `json:"capacity"`
		ActiveLoad int        `json:"active_load"`
		Presence   string     `json:"presence"`
		Lat        *float64   `json:"lat,omitempty"`
		Lng        *float64   `json:"lng,omitempty"`
		LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
	}
	type ridersOut struct {
		Body struct {
			Riders []riderRow `json:"riders"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-riders",
		Method:      http.MethodGet,
		Path:        "/api/ops/riders",
		Summary:     "List riders with active load, presence, and latest Redis coordinates",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *authIn) (*ridersOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		rows, err := pool.Query(ctx, `SELECT id, capacity, active_load, presence FROM riders ORDER BY presence DESC, active_load DESC LIMIT 500`)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		defer rows.Close()

		list := make([]riderRow, 0)
		for rows.Next() {
			var id uuid.UUID
			var r riderRow
			if rows.Scan(&id, &r.Capacity, &r.ActiveLoad, &r.Presence) == nil {
				r.ID = id.String()
				if locSvc != nil {
					if lat, lng, seen, ok := locSvc.GetRiderLocation(ctx, id); ok {
						r.Lat = &lat
						r.Lng = &lng
						r.LastSeenAt = seen
					}
				}
				list = append(list, r)
			}
		}
		out := &ridersOut{}
		out.Body.Riders = list
		return out, nil
	})

	// GET /api/ops/pricing
	type pricingOut struct {
		Body struct {
			RatePerKM float64 `json:"rate_per_km"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-get-pricing",
		Method:      http.MethodGet,
		Path:        "/api/ops/pricing",
		Summary:     "Get current dynamic rider delivery payout rate (₹/km)",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *authIn) (*pricingOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		out := &pricingOut{}
		out.Body.RatePerKM = httpapi.PaiseToRupees(dispatchSvc.GetDeliveryRatePerKMPaise(ctx))
		return out, nil
	})

	// PUT /api/ops/pricing
	type setPricingIn struct {
		Authorization string `header:"Authorization" doc:"Admin Bearer JWT"`
		Body          struct {
			RatePerKM float64 `json:"rate_per_km" minimum:"0.5" maximum:"500" doc:"Delivery payout rate in rupees per km"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-set-pricing",
		Method:      http.MethodPut,
		Path:        "/api/ops/pricing",
		Summary:     "Update dynamic rider delivery payout rate (₹/km)",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *setPricingIn) (*pricingOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		paise, err := httpapi.ParseRupeesToPaise(fmt.Sprintf("%.2f", in.Body.RatePerKM))
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, err.Error(), nil)
		}
		if err := dispatchSvc.SetDeliveryRatePerKMPaise(ctx, paise); err != nil {
			return nil, httpapi.ErrInternal()
		}
		out := &pricingOut{}
		out.Body.RatePerKM = httpapi.PaiseToRupees(paise)
		return out, nil
	})

	// GET /api/ops/surge
	type surgeOut struct {
		Body struct {
			Cells []dispatch.SurgeCell `json:"cells"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-surge",
		Method:      http.MethodGet,
		Path:        "/api/ops/surge",
		Summary:     "List active geohash-5 surge cells",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *authIn) (*surgeOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		cells, err := surgeSvc.ListCells(ctx)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		out := &surgeOut{}
		out.Body.Cells = cells
		return out, nil
	})

	// GET /api/ops/orders?late=true
	type ordersIn struct {
		Late          bool   `query:"late" default:"false"`
		Authorization string `header:"Authorization" doc:"Admin Bearer JWT"`
	}
	type orderSummary struct {
		ID                 string    `json:"id"`
		Status             string    `json:"status"`
		DispatchStatus     string    `json:"dispatch_status"`
		PaymentStatus      string    `json:"payment_status"`
		RiderID            string    `json:"rider_id,omitempty"`
		PromisedDeliveryAt time.Time `json:"promised_delivery_at"`
		CreatedAt          time.Time `json:"created_at"`
	}
	type ordersOut struct {
		Body struct {
			Orders []orderSummary `json:"orders"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-orders",
		Method:      http.MethodGet,
		Path:        "/api/ops/orders",
		Summary:     "List orders (optionally filtered to late orders)",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *ordersIn) (*ordersOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		q := `SELECT id, status, dispatch_status, payment_status, rider_id, promised_delivery_at, created_at FROM orders ORDER BY created_at DESC LIMIT 200`
		if in.Late {
			q = `SELECT id, status, dispatch_status, payment_status, rider_id, promised_delivery_at, created_at FROM orders
				WHERE status NOT IN ('DELIVERED','CANCELLED') AND promised_delivery_at < now()
				ORDER BY promised_delivery_at ASC LIMIT 200`
		}
		rows, err := pool.Query(ctx, q)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		defer rows.Close()

		list := make([]orderSummary, 0)
		for rows.Next() {
			var s orderSummary
			var rid *uuid.UUID
			if rows.Scan(&s.ID, &s.Status, &s.DispatchStatus, &s.PaymentStatus, &rid, &s.PromisedDeliveryAt, &s.CreatedAt) == nil {
				if rid != nil {
					s.RiderID = rid.String()
				}
				list = append(list, s)
			}
		}
		out := &ordersOut{}
		out.Body.Orders = list
		return out, nil
	})

	// POST /api/ops/orders/{id}/reassign
	type reassignIn struct {
		ID            string `path:"id" doc:"Order UUID"`
		Authorization string `header:"Authorization" doc:"Admin Bearer JWT"`
		Body          struct {
			Reason string `json:"reason,omitempty"`
		}
	}
	type reassignOut struct {
		Body struct {
			OrderID string `json:"order_id"`
			Status  string `json:"status"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "ops-reassign-order",
		Method:      http.MethodPost,
		Path:        "/api/ops/orders/{id}/reassign",
		Summary:     "Explicitly release current rider/offer and re-dispatch a READY order",
		Tags:        []string{"Ops"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *reassignIn) (*reassignOut, error) {
		if apiErr := requireAdmin(authSvc, in.Authorization); apiErr != nil {
			return nil, apiErr
		}
		oid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid order id UUID", nil)
		}
		reason := strings.TrimSpace(in.Body.Reason)
		if reason == "" {
			reason = "ADMIN_REASSIGN"
		}
		if err := dispatchSvc.ReleaseAndReassign(ctx, oid, nil, reason); err != nil {
			return nil, httpapi.FromErr(ctx, err)
		}
		out := &reassignOut{}
		out.Body.OrderID = oid.String()
		out.Body.Status = "SEARCHING"
		return out, nil
	})
}

func requireAdmin(authSvc *auth.Service, hdr string) *httpapi.APIError {
	raw := strings.TrimSpace(hdr)
	if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
		raw = strings.TrimSpace(raw[7:])
	}
	p, apiErr := authSvc.VerifyToken(raw)
	if apiErr != nil {
		return apiErr
	}
	return auth.RequireRoles(p, auth.RoleAdmin)
}
