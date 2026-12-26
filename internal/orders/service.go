package orders

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/db"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/jobs"
)

const (
	endpointCreateOrder           = "POST /api/orders"
	maxEvalItemPaise              = int64(100000 * 100) // ₹100,000
	defaultDeliveryRatePerKMPaise = int64(1000)         // ₹10.00/km fallback
	GSTRate                       = 0.18                // 18% GST on (item cost + delivery cost)
	initialSpeedMPS               = 20.0 * 1000.0 / 3600.0
	pickupDwellS        = 90.0
	dropoffDwellS       = 60.0
	defaultDispatchWait = 45.0
)

// Service orchestrates order creation, idempotency, state transitions, and queries.
type Service struct {
	cfg      config.Config
	pool     *pgxpool.Pool
	enqueuer jobs.Enqueuer
	clk      clock.Clock
	pub        EventPublisher
	surge      SurgeLookup
	rateLookup DeliveryRateLookup
	loc        LocationLookup
	eta        ETALookup
}

func NewService(cfg config.Config, pool *pgxpool.Pool, enqueuer jobs.Enqueuer, clk clock.Clock) *Service {
	if clk == nil {
		clk = clock.RealClock{}
	}
	if enqueuer == nil {
		enqueuer = jobs.NoopEnqueuer{}
	}
	return &Service{
		cfg:      cfg,
		pool:     pool,
		enqueuer: enqueuer,
		clk:      clk,
	}
}

func (s *Service) SetPublisher(p EventPublisher)             { s.pub = p }
func (s *Service) SetSurgeLookup(sl SurgeLookup)             { s.surge = sl }
func (s *Service) SetDeliveryRateLookup(r DeliveryRateLookup) { s.rateLookup = r }
func (s *Service) SetLocationLookup(l LocationLookup)        { s.loc = l }
func (s *Service) SetETALookup(e ETALookup)                  { s.eta = e }

// CurrentDeliveryRatePerKMPaise returns the active delivery rate per km in paise.
func (s *Service) CurrentDeliveryRatePerKMPaise(ctx context.Context) int64 {
	if s.rateLookup != nil {
		if v := s.rateLookup.GetDeliveryRatePerKMPaise(ctx); v > 0 {
			return v
		}
	}
	return defaultDeliveryRatePerKMPaise
}

// CreateOrderResult holds the response body and whether it was replayed from idempotency cache.
type CreateOrderResult struct {
	Status   int
	Body     json.RawMessage
	Replayed bool
}

// CreateOrder creates a new order atomically with its Idempotency-Key row (§6.5).
func (s *Service) CreateOrder(ctx context.Context, p auth.Principal, idemKey string, req NormalizedCreateRequest) (CreateOrderResult, *httpapi.APIError) {
	if apiErr := auth.RequireRoles(p, auth.RoleCustomer); apiErr != nil {
		return CreateOrderResult{}, apiErr
	}
	if len(idemKey) == 0 || len(idemKey) > 255 {
		return CreateOrderResult{}, httpapi.ErrBadRequest(httpapi.CodeIdempotencyKeyRequired, "Idempotency-Key header (1-255 chars) is required", nil)
	}

	reqHash, err := req.Fingerprint()
	if err != nil {
		return CreateOrderResult{}, httpapi.ErrInternal()
	}

	var result CreateOrderResult
	var createdOrderID uuid.UUID

	txErr := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		// Step 1: Claim idempotency key inside the same transaction as the order write.
		var inserted int
		err := tx.QueryRow(ctx, `
			INSERT INTO idempotency_keys (user_id, endpoint, key, request_hash)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (user_id, endpoint, key) DO NOTHING
			RETURNING 1
		`, p.UserID, endpointCreateOrder, idemKey, reqHash).Scan(&inserted)

		if errors.Is(err, pgx.ErrNoRows) {
			// Concurrent duplicate blocked on the unique index until first tx committed.
			var existingHash []byte
			var respStatus *int
			var respBody []byte
			err = tx.QueryRow(ctx, `
				SELECT request_hash, response_status, response_body
				FROM idempotency_keys
				WHERE user_id = $1 AND endpoint = $2 AND key = $3
			`, p.UserID, endpointCreateOrder, idemKey).Scan(&existingHash, &respStatus, &respBody)
			if err != nil {
				return err
			}
			if !bytes.Equal(existingHash, reqHash) {
				return httpapi.ErrUnprocessable(
					httpapi.CodeIdempotencyKeyReused,
					"Idempotency-Key was already used with a different request payload",
					nil,
				)
			}
			status := http.StatusCreated
			if respStatus != nil {
				status = *respStatus
			}
			result = CreateOrderResult{
				Status:   status,
				Body:     respBody,
				Replayed: true,
			}
			return nil
		}
		if err != nil {
			return err
		}

		// Step 2: Load restaurant coordinates and prep estimate.
		var pickup geo.Point
		var prepEstS int
		err = tx.QueryRow(ctx, `
			SELECT lat, lng, prep_estimate_s FROM restaurants WHERE id = $1
		`, req.RestaurantID).Scan(&pickup.Lat, &pickup.Lng, &prepEstS)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpapi.ErrNotFound(httpapi.CodeRestaurantNotFound, "Restaurant not found")
			}
			return err
		}

		// Step 3: Determine dropoff (falls back to customer default address if omitted).
		var dropoff geo.Point
		if req.Dropoff != nil {
			dropoff = *req.Dropoff
		} else {
			var defLat, defLng *float64
			if err := tx.QueryRow(ctx, `SELECT default_lat, default_lng FROM customers WHERE id = $1`, p.UserID).Scan(&defLat, &defLng); err != nil {
				return err
			}
			if defLat == nil || defLng == nil {
				return httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "dropoff location is required", []httpapi.ValidationIssue{{Field: "dropoff", Issue: "required when customer has no default address"}})
			}
			dropoff = geo.Point{Lat: *defLat, Lng: *defLng}
		}

		// Step 4: Price items (server menu price wins; eval catalog fallback otherwise).
		type pricedItem struct {
			menuItemID *uuid.UUID
			name       string
			unitPaise  int64
			qty        int
		}
		items := make([]pricedItem, 0, len(req.Items))
		var subtotal int64

		if len(req.Items) > 0 {
			for _, it := range req.Items {
				var unit int64
				name := it.Name
				matched := false
				if it.MenuItemID != nil {
					var dbName string
					var dbPrice int64
					err := tx.QueryRow(ctx, `
						SELECT name, price_paise FROM menu_items
						WHERE id = $1 AND restaurant_id = $2 AND available = true
					`, *it.MenuItemID, req.RestaurantID).Scan(&dbName, &dbPrice)
					if err == nil {
						name = dbName
						unit = dbPrice // server price always overrides client price
						matched = true
					}
				}
				if !matched {
					if it.ClientPaise != nil {
						if *it.ClientPaise < 1 || *it.ClientPaise > maxEvalItemPaise {
							return httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "item price must be between 0.01 and 100000", nil)
						}
						unit = *it.ClientPaise
					} else {
						unit = s.cfg.EvalDefaultItemPaise
					}
				}
				var menuID *uuid.UUID
				if matched {
					menuID = it.MenuItemID
				}
				items = append(items, pricedItem{
					menuItemID: menuID,
					name:       name,
					unitPaise:  unit,
					qty:        it.Quantity,
				})
				subtotal += unit * int64(it.Quantity)
			}
		} else if req.FallbackTotal != nil {
			if *req.FallbackTotal < 1 || *req.FallbackTotal > maxEvalItemPaise {
				return httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "total must be between 0.01 and 100000", nil)
			}
			items = append(items, pricedItem{
				name:      "Order",
				unitPaise: *req.FallbackTotal,
				qty:       1,
			})
			subtotal = *req.FallbackTotal
		}

		ratePerKMPaise := s.CurrentDeliveryRatePerKMPaise(ctx)
		roadDistM := geo.RoadDistanceMeters(pickup, dropoff)
		deliveryFee := int64(math.Round((roadDistM / 1000.0) * float64(ratePerKMPaise)))
		surgeMult := 1.00
		if s.cfg.SurgeEnabled && s.cfg.SurgePricingEnabled && s.surge != nil {
			surgeMult = s.surge.MultiplierForLocation(ctx, pickup)
			if surgeMult < 1.00 {
				surgeMult = 1.00
			}
			deliveryFee = int64(math.Round(float64(deliveryFee) * surgeMult))
		}
		taxPaise := int64(math.Round(float64(subtotal+deliveryFee) * GSTRate))
		totalPaise := subtotal + deliveryFee + taxPaise
		if totalPaise <= 0 {
			return httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "Order total must be positive", nil)
		}

		// Step 5: Compute initial promised_delivery_at rounded up to the next 5 minutes.
		now := s.clk.Now()
		tripS := geo.RoadDistanceMeters(pickup, dropoff) / initialSpeedMPS
		initETAS := float64(prepEstS) + defaultDispatchWait + pickupDwellS + tripS + dropoffDwellS
		rawPromised := now.Add(time.Duration(initETAS) * time.Second)
		promised := roundUpTo5Min(rawPromised)

		// Step 6: Insert order, items, and initial audit event.
		orderID := uuid.New()
		createdOrderID = orderID
		var createdAt time.Time
		err = tx.QueryRow(ctx, `
			INSERT INTO orders (
				id, customer_id, restaurant_id, status, payment_status, dispatch_status,
				subtotal_paise, delivery_fee_paise, surge_multiplier, total_paise, currency,
				dropoff_lat, dropoff_lng, prep_estimate_s, promised_delivery_at, idempotency_key
			) VALUES (
				$1, $2, $3, 'PLACED', 'PENDING', 'NOT_STARTED',
				$4, $5, $6, $7, 'INR',
				$8, $9, $10, $11, $12
			)
			RETURNING created_at
		`, orderID, p.UserID, req.RestaurantID, subtotal, deliveryFee, surgeMult, totalPaise,
			dropoff.Lat, dropoff.Lng, prepEstS, promised, idemKey).Scan(&createdAt)
		if err != nil {
			return err
		}

		itemDTOs := make([]OrderItemDTO, 0, len(items))
		for i, it := range items {
			if _, err := tx.Exec(ctx, `
				INSERT INTO order_items (order_id, line_no, menu_item_id, name, unit_price_paise, quantity)
				VALUES ($1, $2, $3, $4, $5, $6)
			`, orderID, i+1, it.menuItemID, it.name, it.unitPaise, it.qty); err != nil {
				return err
			}
			var mid string
			if it.menuItemID != nil {
				mid = it.menuItemID.String()
			}
			itemDTOs = append(itemDTOs, OrderItemDTO{
				MenuItemID: mid,
				Name:       it.name,
				Quantity:   it.qty,
				UnitPrice:  httpapi.PaiseToRupees(it.unitPaise),
			})
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, to_status, actor_role, actor_id, data)
			VALUES ($1, 'STATUS_CHANGED', 'PLACED', 'CUSTOMER', $2, '{}'::jsonb)
		`, orderID, p.UserID); err != nil {
			return err
		}

		dto := &OrderDTO{
			ID:                 orderID.String(),
			Status:             StatusPlaced,
			Total:              httpapi.PaiseToRupees(totalPaise),
			Currency:           "INR",
			Subtotal:           httpapi.PaiseToRupees(subtotal),
			DeliveryFee:        httpapi.PaiseToRupees(deliveryFee),
			Tax:                httpapi.PaiseToRupees(taxPaise),
			TaxRate:            GSTRate,
			SurgeMultiplier:    surgeMult,
			PaymentStatus:      PayPending,
			DispatchStatus:     DispatchNotStarted,
			CustomerID:         p.UserID.String(),
			RestaurantID:       req.RestaurantID.String(),
			Items:              itemDTOs,
			Pickup:             pickup,
			Dropoff:            dropoff,
			PromisedDeliveryAt: promised,
			PrepEstimateS:      prepEstS,
			Timeline: []TimelineEventDTO{{
				Kind:  "STATUS_CHANGED",
				To:    StatusPlaced,
				At:    createdAt,
				Actor: "CUSTOMER",
			}},
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		}
		if s.eta != nil {
			dto.ETA = s.eta.ComputeOrderETA(ctx, dto)
		}

		body, err := json.Marshal(dto)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE idempotency_keys
			SET response_status = $1, response_body = $2::jsonb
			WHERE user_id = $3 AND endpoint = $4 AND key = $5
		`, http.StatusCreated, body, p.UserID, endpointCreateOrder, idemKey); err != nil {
			return err
		}

		result = CreateOrderResult{
			Status:   http.StatusCreated,
			Body:     body,
			Replayed: false,
		}

		if s.pub != nil {
			oid := createdOrderID
			tx.AfterCommit(func(postCtx context.Context) {
				s.pub.SyncOrderTrack(postCtx, oid)
			})
		}
		return nil
	})

	if txErr != nil {
		return CreateOrderResult{}, httpapi.FromErr(ctx, txErr)
	}
	return result, nil
}

// TransitionStatus executes a guarded compare-and-set order transition inside one transaction.
func (s *Service) TransitionStatus(ctx context.Context, orderID uuid.UUID, to string, actor Actor, reason string) (*OrderDTO, *httpapi.APIError) {
	normTo, ok := NormalizeStatus(to)
	if !ok {
		return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, fmt.Sprintf("invalid status %q", to), nil)
	}

	var isNoOp bool
	var fromStatus string

	txErr := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		// Lock 1 in global lock order: orders -> dispatch_offers -> riders.
		var state OrderState
		var dispatchStatus string
		var paidAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT status, payment_status, dispatch_status, customer_id, restaurant_id, rider_id, paid_at
			FROM orders
			WHERE id = $1
			FOR UPDATE
		`, orderID).Scan(&state.Status, &state.PaymentStatus, &dispatchStatus,
			&state.CustomerID, &state.RestaurantID, &state.RiderID, &paidAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
			}
			return err
		}
		fromStatus = state.Status

		noop, apiErr := ValidateTransition(state, normTo, actor)
		if apiErr != nil {
			return apiErr
		}
		if noop {
			isNoOp = true
			return nil
		}

		now := s.clk.Now()
		var releaseRiderID *uuid.UUID
		var actorIDArg any
		if actor.ID != nil {
			actorIDArg = *actor.ID
		}

		switch normTo {
		case StatusAccepted:
			tag, err := tx.Exec(ctx, `
				UPDATE orders
				SET status = 'ACCEPTED', accepted_at = now(), updated_at = now(), version = version + 1
				WHERE id = $1 AND status = 'PLACED' AND payment_status = 'PAID'
			`, orderID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpapi.ErrConflict(httpapi.CodeInvalidTransition, "Order state changed concurrently", nil)
			}

		case StatusReady:
			tag, err := tx.Exec(ctx, `
				UPDATE orders
				SET status = 'READY', dispatch_status = 'SEARCHING', ready_at = now(), updated_at = now(), version = version + 1
				WHERE id = $1 AND status = 'ACCEPTED'
			`, orderID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpapi.ErrConflict(httpapi.CodeInvalidTransition, "Order state changed concurrently", nil)
			}
			// Enqueue dispatch job atomically in the exact same transaction.
			if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.DispatchOrderArgs{
				OrderID: orderID,
				Round:   0,
			}, &river.InsertOpts{
				Queue:       jobs.QueueDispatch,
				MaxAttempts: 5,
			}); err != nil {
				return fmt.Errorf("enqueue dispatch_order: %w", err)
			}

		case StatusPickedUp:
			tag, err := tx.Exec(ctx, `
				UPDATE orders
				SET status = 'PICKED_UP', picked_up_at = now(), updated_at = now(), version = version + 1
				WHERE id = $1 AND status = 'READY'
			`, orderID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpapi.ErrConflict(httpapi.CodeInvalidTransition, "Order state changed concurrently", nil)
			}

		case StatusDelivered:
			tag, err := tx.Exec(ctx, `
				UPDATE orders
				SET status = 'DELIVERED', delivered_at = now(), updated_at = now(), version = version + 1
				WHERE id = $1 AND status = 'PICKED_UP'
			`, orderID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpapi.ErrConflict(httpapi.CodeInvalidTransition, "Order state changed concurrently", nil)
			}
			if state.RiderID != nil {
				releaseRiderID = state.RiderID
				// Lock order respected: orders (locked) -> riders.
				if _, err := tx.Exec(ctx, `
					UPDATE riders SET active_load = GREATEST(active_load - 1, 0) WHERE id = $1
				`, *state.RiderID); err != nil {
					return err
				}
				if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.RiderAvailableArgs{
					RiderID: *state.RiderID,
				}, nil); err != nil {
					return fmt.Errorf("enqueue rider_available: %w", err)
				}
			}

		case StatusCancelled:
			newPayStatus := state.PaymentStatus
			if state.PaymentStatus == PayPaid {
				newPayStatus = PayRefundPending
			}
			// Cancel any PENDING offer (lock 2: dispatch_offers).
			if _, err := tx.Exec(ctx, `
				UPDATE dispatch_offers
				SET status = 'CANCELLED', responded_at = now(), close_reason = 'ORDER_CANCELLED'
				WHERE order_id = $1 AND status = 'PENDING'
			`, orderID); err != nil {
				return err
			}
			// If a rider was assigned, release them (lock 3: riders).
			if state.RiderID != nil && (state.Status == StatusReady || state.Status == StatusPickedUp) {
				releaseRiderID = state.RiderID
				if _, err := tx.Exec(ctx, `
					UPDATE dispatch_offers
					SET status = 'CANCELLED', responded_at = now(), close_reason = 'ORDER_CANCELLED'
					WHERE order_id = $1 AND status = 'ACCEPTED'
				`, orderID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE riders SET active_load = GREATEST(active_load - 1, 0) WHERE id = $1
				`, *state.RiderID); err != nil {
					return err
				}
				if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.RiderAvailableArgs{
					RiderID: *state.RiderID,
				}, nil); err != nil {
					return fmt.Errorf("enqueue rider_available: %w", err)
				}
			}
			var reasonArg any
			if reason != "" {
				reasonArg = reason
			}
			tag, err := tx.Exec(ctx, `
				UPDATE orders
				SET status = 'CANCELLED',
					payment_status = $2,
					rider_id = NULL,
					dispatch_status = 'NOT_STARTED',
					cancel_reason = $3,
					cancelled_at = now(),
					updated_at = now(),
					version = version + 1
				WHERE id = $1 AND status = $4
			`, orderID, newPayStatus, reasonArg, state.Status)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpapi.ErrConflict(httpapi.CodeInvalidTransition, "Order state changed concurrently", nil)
			}
			if state.PaymentStatus == PayPaid {
				_, _ = tx.Exec(ctx, `
					UPDATE payments SET status = 'REFUND_PENDING'
					WHERE order_id = $1 AND status = 'SUCCEEDED'
				`, orderID)
			}
		}

		eventData, _ := json.Marshal(map[string]any{"reason": reason})
		if reason == "" {
			eventData = []byte(`{}`)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, from_status, to_status, actor_role, actor_id, data)
			VALUES ($1, 'STATUS_CHANGED', $2, $3, $4, $5, $6::jsonb)
		`, orderID, state.Status, normTo, string(actor.Kind), actorIDArg, eventData); err != nil {
			return err
		}

		if s.pub != nil {
			from := state.Status
			toStatus := normTo
			actorName := string(actor.Kind)
			rid := releaseRiderID
			tx.AfterCommit(func(postCtx context.Context) {
				if rid != nil {
					s.pub.RemoveRiderOrder(postCtx, *rid, orderID)
				}
				s.pub.SyncOrderTrack(postCtx, orderID)
				s.pub.PublishStatusChanged(postCtx, orderID, from, toStatus, actorName, now)
			})
		}
		_ = fromStatus
		return nil
	})

	if txErr != nil {
		return nil, httpapi.FromErr(ctx, txErr)
	}
	_ = isNoOp
	return s.LoadOrderDTO(ctx, orderID)
}

// GetOrder enforces ownership checks and returns the full OrderDTO.
func (s *Service) GetOrder(ctx context.Context, p auth.Principal, orderID uuid.UUID) (*OrderDTO, *httpapi.APIError) {
	allowed, exists, err := s.CanViewOrder(ctx, p, orderID)
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	if !exists {
		return nil, httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
	}
	if !allowed {
		return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "You do not have access to this order")
	}
	return s.LoadOrderDTO(ctx, orderID)
}

// CanViewOrder checks whether p may read or subscribe to orderID:
// owning customer, owning restaurant, assigned or pending-offered rider, or admin.
func (s *Service) CanViewOrder(ctx context.Context, p auth.Principal, orderID uuid.UUID) (allowed bool, exists bool, err error) {
	var customerID, restaurantID uuid.UUID
	var riderID *uuid.UUID
	err = s.pool.QueryRow(ctx, `
		SELECT customer_id, restaurant_id, rider_id FROM orders WHERE id = $1
	`, orderID).Scan(&customerID, &restaurantID, &riderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil
		}
		return false, false, err
	}
	switch p.Role {
	case auth.RoleAdmin:
		return true, true, nil
	case auth.RoleCustomer:
		return customerID == p.UserID, true, nil
	case auth.RoleRestaurant:
		return restaurantID == p.UserID, true, nil
	case auth.RoleRider:
		if riderID != nil && *riderID == p.UserID {
			return true, true, nil
		}
		var offered bool
		if qErr := s.pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM dispatch_offers WHERE order_id = $1 AND rider_id = $2 AND status = 'PENDING')
		`, orderID, p.UserID).Scan(&offered); qErr != nil {
			return false, true, qErr
		}
		return offered, true, nil
	default:
		return false, true, nil
	}
}

// ListMyOrders returns recent orders owned by the caller.
func (s *Service) ListMyOrders(ctx context.Context, p auth.Principal, statusFilter string, limit int) ([]*OrderDTO, *httpapi.APIError) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var rows pgx.Rows
	var err error
	col := "customer_id"
	switch p.Role {
	case auth.RoleRestaurant:
		col = "restaurant_id"
	case auth.RoleRider:
		col = "rider_id"
	case auth.RoleAdmin:
		col = ""
	}

	if col == "" {
		if statusFilter != "" {
			rows, err = s.pool.Query(ctx, `SELECT id FROM orders WHERE status = $1 ORDER BY created_at DESC LIMIT $2`, statusFilter, limit)
		} else {
			rows, err = s.pool.Query(ctx, `SELECT id FROM orders ORDER BY created_at DESC LIMIT $1`, limit)
		}
	} else {
		if statusFilter != "" {
			rows, err = s.pool.Query(ctx, fmt.Sprintf(`SELECT id FROM orders WHERE %s = $1 AND status = $2 ORDER BY created_at DESC LIMIT $3`, col), p.UserID, statusFilter, limit)
		} else {
			rows, err = s.pool.Query(ctx, fmt.Sprintf(`SELECT id FROM orders WHERE %s = $1 ORDER BY created_at DESC LIMIT $2`, col), p.UserID, limit)
		}
	}
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, httpapi.ErrInternal()
		}
		ids = append(ids, id)
	}
	out := make([]*OrderDTO, 0, len(ids))
	for _, id := range ids {
		dto, apiErr := s.LoadOrderDTO(ctx, id)
		if apiErr == nil && dto != nil {
			out = append(out, dto)
		}
	}
	return out, nil
}

// ListRestaurantOrders returns orders for a specific restaurant (owner or admin).
func (s *Service) ListRestaurantOrders(ctx context.Context, p auth.Principal, restaurantID uuid.UUID, statusFilter string, limit int) ([]*OrderDTO, *httpapi.APIError) {
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RoleRestaurant && p.UserID == restaurantID) {
		return nil, httpapi.ErrForbidden(httpapi.CodeForbidden, "Cannot view another restaurant's orders")
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var rows pgx.Rows
	var err error
	if statusFilter != "" {
		norm, ok := NormalizeStatus(statusFilter)
		if !ok {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "invalid status filter", nil)
		}
		rows, err = s.pool.Query(ctx, `
			SELECT id FROM orders WHERE restaurant_id = $1 AND status = $2 ORDER BY created_at DESC LIMIT $3
		`, restaurantID, norm, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id FROM orders WHERE restaurant_id = $1 ORDER BY created_at DESC LIMIT $2
		`, restaurantID, limit)
	}
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, httpapi.ErrInternal()
		}
		ids = append(ids, id)
	}
	out := make([]*OrderDTO, 0, len(ids))
	for _, id := range ids {
		dto, apiErr := s.LoadOrderDTO(ctx, id)
		if apiErr == nil && dto != nil {
			out = append(out, dto)
		}
	}
	return out, nil
}

// LoadOrderDTO fetches the complete OrderDTO including items, pickup/dropoff, timeline, rider location, and ETA.
func (s *Service) LoadOrderDTO(ctx context.Context, orderID uuid.UUID) (*OrderDTO, *httpapi.APIError) {
	var (
		dto           OrderDTO
		subtotalPaise int64
		deliveryPaise int64
		totalPaise    int64
		riderID       *uuid.UUID
		cancelReason  *string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT o.id, o.customer_id, o.restaurant_id, o.rider_id,
			o.status, o.payment_status, o.dispatch_status,
			o.subtotal_paise, o.delivery_fee_paise, o.surge_multiplier::double precision, o.total_paise,
			trim(o.currency), r.lat, r.lng, o.dropoff_lat, o.dropoff_lng,
			o.prep_estimate_s, o.promised_delivery_at, o.cancel_reason,
			o.created_at, o.paid_at, o.accepted_at, o.ready_at, o.assigned_at,
			o.picked_up_at, o.delivered_at, o.cancelled_at, o.updated_at
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = $1
	`, orderID).Scan(
		&dto.ID, &dto.CustomerID, &dto.RestaurantID, &riderID,
		&dto.Status, &dto.PaymentStatus, &dto.DispatchStatus,
		&subtotalPaise, &deliveryPaise, &dto.SurgeMultiplier, &totalPaise,
		&dto.Currency, &dto.Pickup.Lat, &dto.Pickup.Lng, &dto.Dropoff.Lat, &dto.Dropoff.Lng,
		&dto.PrepEstimateS, &dto.PromisedDeliveryAt, &cancelReason,
		&dto.CreatedAt, &dto.PaidAt, &dto.AcceptedAt, &dto.ReadyAt, &dto.AssignedAt,
		&dto.PickedUpAt, &dto.DeliveredAt, &dto.CancelledAt, &dto.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
		}
		return nil, httpapi.ErrInternal()
	}

	taxPaise := totalPaise - subtotalPaise - deliveryPaise
	if taxPaise < 0 {
		taxPaise = 0
	}
	dto.Subtotal = httpapi.PaiseToRupees(subtotalPaise)
	dto.DeliveryFee = httpapi.PaiseToRupees(deliveryPaise)
	dto.Tax = httpapi.PaiseToRupees(taxPaise)
	dto.TaxRate = GSTRate
	dto.Total = httpapi.PaiseToRupees(totalPaise)
	if cancelReason != nil {
		dto.CancelReason = *cancelReason
	}
	if riderID != nil {
		dto.RiderID = riderID.String()
		rs := &RiderSummaryDTO{ID: riderID.String()}
		if s.loc != nil {
			if lat, lng, seen, ok := s.loc.GetRiderLocation(ctx, *riderID); ok {
				rs.Lat = &lat
				rs.Lng = &lng
				rs.LastSeenAt = seen
			}
		}
		dto.Rider = rs
	}

	// Items.
	itemRows, err := s.pool.Query(ctx, `
		SELECT menu_item_id, name, unit_price_paise, quantity
		FROM order_items WHERE order_id = $1 ORDER BY line_no ASC
	`, orderID)
	if err == nil {
		defer itemRows.Close()
		dto.Items = make([]OrderItemDTO, 0)
		for itemRows.Next() {
			var mid *uuid.UUID
			var name string
			var unit int64
			var qty int
			if itemRows.Scan(&mid, &name, &unit, &qty) == nil {
				var ms string
				if mid != nil {
					ms = mid.String()
				}
				dto.Items = append(dto.Items, OrderItemDTO{
					MenuItemID: ms,
					Name:       name,
					Quantity:   qty,
					UnitPrice:  httpapi.PaiseToRupees(unit),
				})
			}
		}
	}

	// Timeline events.
	evRows, err := s.pool.Query(ctx, `
		SELECT kind, from_status, to_status, actor_role, data, created_at
		FROM order_events WHERE order_id = $1 ORDER BY id ASC
	`, orderID)
	if err == nil {
		defer evRows.Close()
		dto.Timeline = make([]TimelineEventDTO, 0)
		for evRows.Next() {
			var kind string
			var from, to, actor *string
			var dataBytes []byte
			var at time.Time
			if evRows.Scan(&kind, &from, &to, &actor, &dataBytes, &at) == nil {
				ev := TimelineEventDTO{Kind: kind, At: at}
				if from != nil {
					ev.From = *from
				}
				if to != nil {
					ev.To = *to
				}
				if actor != nil {
					ev.Actor = *actor
				}
				if len(dataBytes) > 0 && string(dataBytes) != "{}" {
					var m map[string]any
					if json.Unmarshal(dataBytes, &m) == nil {
						ev.Data = m
					}
				}
				dto.Timeline = append(dto.Timeline, ev)
			}
		}
	}

	if s.eta != nil {
		dto.ETA = s.eta.ComputeOrderETA(ctx, &dto)
	}
	return &dto, nil
}

func roundUpTo5Min(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Second)
	rem := t.Unix() % 300
	if rem == 0 {
		return t
	}
	return t.Add(time.Duration(300-rem) * time.Second)
}
