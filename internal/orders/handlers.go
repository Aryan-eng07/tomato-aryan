package orders

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/httpapi"
)

// RegisterRoutes mounts order endpoints using chi (for lenient body decoding & raw JSON replay)
// and registers OpenAPI metadata on Huma so /docs stays complete.
func RegisterRoutes(router chi.Router, api huma.API, svc *Service, authSvc *auth.Service, rl *httpapi.RateLimiter) {
	// POST /api/orders (lenient body + Idempotency-Key + exact replay)
	router.With(authSvc.Middleware(false)).Post("/api/orders", func(w http.ResponseWriter, r *http.Request) {
		p, apiErr := auth.MustPrincipal(r.Context())
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		if rlErr := rl.CheckWrite(w, r, "order_create", p.UserID.String(), httpapi.LimitOrderCreate); rlErr != nil {
			httpapi.WriteError(w, r, rlErr)
			return
		}
		idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Failed to read request body", nil))
			return
		}
		req, apiErr := ParseLenientCreateRequest(raw)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		res, apiErr := svc.CreateOrder(r.Context(), p, idemKey, req)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		if res.Replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(res.Status)
		_, _ = w.Write(res.Body)
	})

	// POST /api/orders/{id}/status (lenient status casing & CANCELED alias)
	router.With(authSvc.Middleware(false)).Post("/api/orders/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		p, apiErr := auth.MustPrincipal(r.Context())
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		if rlErr := rl.CheckWrite(w, r, "order_status", p.UserID.String(), httpapi.LimitOrderStatus); rlErr != nil {
			httpapi.WriteError(w, r, rlErr)
			return
		}
		orderID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid order id UUID", nil))
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			httpapi.WriteError(w, r, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Failed to read request body", nil))
			return
		}
		status, reason, apiErr := ParseStatusRequest(raw)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		dto, apiErr := svc.TransitionStatus(r.Context(), orderID, status, ActorFromPrincipal(p), reason)
		if apiErr != nil {
			httpapi.WriteError(w, r, apiErr)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, dto)
	})

	// GET /api/orders/{id}
	type getOrderIn struct {
		ID            string `path:"id" doc:"Order UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type getOrderOut struct {
		Body *OrderDTO
	}
	huma.Register(api, huma.Operation{
		OperationID: "orders-get",
		Method:      http.MethodGet,
		Path:        "/api/orders/{id}",
		Summary:     "Fetch order details, live rider position, ETA, and timeline",
		Tags:        []string{"Orders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *getOrderIn) (*getOrderOut, error) {
		raw := strings.TrimSpace(in.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := authSvc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		oid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid order id UUID", nil)
		}
		dto, apiErr := svc.GetOrder(ctx, p, oid)
		if apiErr != nil {
			return nil, apiErr
		}
		return &getOrderOut{Body: dto}, nil
	})

	// GET /api/orders
	type listOrdersIn struct {
		Status        string `query:"status" doc:"Optional status filter"`
		Limit         int    `query:"limit" default:"50" minimum:"1" maximum:"100"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type listOrdersOut struct {
		Body struct {
			Orders []*OrderDTO `json:"orders"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "orders-list-mine",
		Method:      http.MethodGet,
		Path:        "/api/orders",
		Summary:     "List orders belonging to the authenticated caller",
		Tags:        []string{"Orders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *listOrdersIn) (*listOrdersOut, error) {
		raw := strings.TrimSpace(in.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := authSvc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		statusFilter := ""
		if strings.TrimSpace(in.Status) != "" {
			norm, ok := NormalizeStatus(in.Status)
			if !ok {
				return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid status filter", nil)
			}
			statusFilter = norm
		}
		list, apiErr := svc.ListMyOrders(ctx, p, statusFilter, in.Limit)
		if apiErr != nil {
			return nil, apiErr
		}
		out := &listOrdersOut{}
		out.Body.Orders = list
		return out, nil
	})

	// GET /api/pricing (public rate per km & GST rate for cart breakdown)
	type publicPricingOut struct {
		Body struct {
			RatePerKM float64 `json:"rate_per_km"`
			GSTRate   float64 `json:"gst_rate"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "pricing-get",
		Method:      http.MethodGet,
		Path:        "/api/pricing",
		Summary:     "Get public delivery rate per km and GST rate",
		Tags:        []string{"Restaurants"},
	}, func(ctx context.Context, _ *struct{}) (*publicPricingOut, error) {
		out := &publicPricingOut{}
		out.Body.RatePerKM = httpapi.PaiseToRupees(svc.CurrentDeliveryRatePerKMPaise(ctx))
		out.Body.GSTRate = GSTRate
		return out, nil
	})

	// GET /api/restaurants
	type listRestIn struct {
		Limit int `query:"limit" default:"50" minimum:"1" maximum:"200"`
	}
	type listRestOut struct {
		Body struct {
			Restaurants []RestaurantDTO `json:"restaurants"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "restaurants-list",
		Method:      http.MethodGet,
		Path:        "/api/restaurants",
		Summary:     "List restaurants available for ordering",
		Tags:        []string{"Restaurants"},
	}, func(ctx context.Context, in *listRestIn) (*listRestOut, error) {
		list, apiErr := svc.ListRestaurants(ctx, in.Limit)
		if apiErr != nil {
			return nil, apiErr
		}
		out := &listRestOut{}
		out.Body.Restaurants = list
		return out, nil
	})

	// GET /api/restaurants/{id}/menu
	type restMenuIn struct {
		ID string `path:"id" doc:"Restaurant UUID"`
	}
	type restMenuOut struct {
		Body struct {
			Items []MenuItemDTO `json:"items"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "restaurants-menu",
		Method:      http.MethodGet,
		Path:        "/api/restaurants/{id}/menu",
		Summary:     "List available menu items for a restaurant",
		Tags:        []string{"Restaurants"},
	}, func(ctx context.Context, in *restMenuIn) (*restMenuOut, error) {
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid restaurant id UUID", nil)
		}
		items, apiErr := svc.ListRestaurantMenu(ctx, rid)
		if apiErr != nil {
			return nil, apiErr
		}
		out := &restMenuOut{}
		out.Body.Items = items
		return out, nil
	})

	// POST /api/restaurants/{id}/menu
	type createMenuIn struct {
		ID            string `path:"id" doc:"Restaurant UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
		Body          struct {
			Name      string  `json:"name" minLength:"1" maxLength:"160" doc:"Dish name"`
			Price     float64 `json:"price" minimum:"0.01" doc:"Price in rupees (e.g. 120 or 159.50)"`
			Available *bool   `json:"available,omitempty" doc:"Defaults to true"`
		}
	}
	type createMenuOut struct {
		Body MenuItemDTO
	}
	huma.Register(api, huma.Operation{
		OperationID:   "restaurants-menu-create",
		Method:        http.MethodPost,
		Path:          "/api/restaurants/{id}/menu",
		Summary:       "Add a menu item with price to a restaurant",
		Tags:          []string{"Restaurants"},
		Security:      []map[string][]string{{"bearerAuth": {}}},
		DefaultStatus: http.StatusCreated,
	}, func(ctx context.Context, in *createMenuIn) (*createMenuOut, error) {
		raw := strings.TrimSpace(in.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := authSvc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid restaurant id UUID", nil)
		}
		if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRestaurant && p.UserID == rid) {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Only the owning restaurant or admin can add menu items")
		}
		paise, err := httpapi.ParseRupeesToPaise(fmt.Sprintf("%.2f", in.Body.Price))
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, err.Error(), nil)
		}
		avail := true
		if in.Body.Available != nil {
			avail = *in.Body.Available
		}
		item, apiErr := svc.CreateMenuItem(ctx, rid, in.Body.Name, paise, avail)
		if apiErr != nil {
			return nil, apiErr
		}
		return &createMenuOut{Body: item}, nil
	})

	// DELETE /api/restaurants/{id}/menu/{itemId}
	type deleteMenuIn struct {
		ID            string `path:"id" doc:"Restaurant UUID"`
		ItemID        string `path:"itemId" doc:"Menu item UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type deleteMenuOut struct {
		Body struct {
			Deleted bool   `json:"deleted"`
			ID      string `json:"id"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "restaurants-menu-delete",
		Method:      http.MethodDelete,
		Path:        "/api/restaurants/{id}/menu/{itemId}",
		Summary:     "Delete a menu item from a restaurant",
		Tags:        []string{"Restaurants"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *deleteMenuIn) (*deleteMenuOut, error) {
		raw := strings.TrimSpace(in.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := authSvc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid restaurant id UUID", nil)
		}
		itemID, err := uuid.Parse(in.ItemID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid item id UUID", nil)
		}
		if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRestaurant && p.UserID == rid) {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Only the owning restaurant or admin can delete menu items")
		}
		if apiErr := svc.DeleteMenuItem(ctx, rid, itemID); apiErr != nil {
			return nil, apiErr
		}
		out := &deleteMenuOut{}
		out.Body.Deleted = true
		out.Body.ID = itemID.String()
		return out, nil
	})

	// GET /api/restaurants/{id}/summary
	type restSummaryIn struct {
		ID            string `path:"id" doc:"Restaurant UUID"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type restSummaryOut struct {
		Body RestaurantSummaryDTO
	}
	huma.Register(api, huma.Operation{
		OperationID: "restaurants-summary",
		Method:      http.MethodGet,
		Path:        "/api/restaurants/{id}/summary",
		Summary:     "Order counts, cancellations/returns, and revenue summary for a restaurant",
		Tags:        []string{"Restaurants"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *restSummaryIn) (*restSummaryOut, error) {
		raw := strings.TrimSpace(in.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := authSvc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid restaurant id UUID", nil)
		}
		if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRestaurant && p.UserID == rid) {
			return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Only the owning restaurant or admin can view summary")
		}
		sum, apiErr := svc.GetRestaurantSummary(ctx, rid)
		if apiErr != nil {
			return nil, apiErr
		}
		return &restSummaryOut{Body: sum}, nil
	})

	// GET /api/restaurants/{id}/orders
	type restOrdersIn struct {
		ID            string `path:"id" doc:"Restaurant UUID"`
		Status        string `query:"status" doc:"Optional status filter"`
		Limit         int    `query:"limit" default:"50" minimum:"1" maximum:"100"`
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "restaurants-list-orders",
		Method:      http.MethodGet,
		Path:        "/api/restaurants/{id}/orders",
		Summary:     "List orders for a restaurant",
		Tags:        []string{"Orders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, in *restOrdersIn) (*listOrdersOut, error) {
		raw := strings.TrimSpace(in.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := authSvc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		rid, err := uuid.Parse(in.ID)
		if err != nil {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid restaurant id UUID", nil)
		}
		list, apiErr := svc.ListRestaurantOrders(ctx, p, rid, in.Status, in.Limit)
		if apiErr != nil {
			return nil, apiErr
		}
		out := &listOrdersOut{}
		out.Body.Orders = list
		return out, nil
	})

	// Register OpenAPI documentation entries for chi-handled lenient routes.
	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "orders-create",
		Method:      http.MethodPost,
		Path:        "/api/orders",
		Summary:     "Create an order (idempotent via Idempotency-Key header)",
		Description: "Accepts canonical fields and common aliases (restaurantId, qty, item_id, unit_price, delivery_location).",
		Tags:        []string{"Orders"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
		Parameters: []*huma.Param{
			{
				Name:     "Idempotency-Key",
				In:       "header",
				Required: true,
				Schema:   &huma.Schema{Type: "string", MinLength: ptrInt(1), MaxLength: ptrInt(255)},
			},
		},
		Responses: map[string]*huma.Response{
			"201": {Description: "Order created"},
			"400": {Description: "Validation or missing Idempotency-Key"},
			"404": {Description: "Restaurant not found"},
			"422": {Description: "Idempotency key reused with a different body"},
		},
	})
	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "orders-update-status",
		Method:      http.MethodPost,
		Path:        "/api/orders/{id}/status",
		Summary:     "Transition order status through the state machine",
		Tags:        []string{"Orders"},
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
			"200": {Description: "Order transitioned"},
			"403": {Description: "Forbidden or not assigned rider"},
			"409": {Description: "Invalid transition or PAYMENT_REQUIRED"},
		},
	})
}

func ptrInt(v int) *int { return &v }
