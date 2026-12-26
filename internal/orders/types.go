package orders

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/geo"
)

// EventPublisher decouples post-commit Redis tracking publishes from the orders package.
type EventPublisher interface {
	PublishStatusChanged(ctx context.Context, orderID uuid.UUID, fromStatus, toStatus, actor string, at time.Time)
	SyncOrderTrack(ctx context.Context, orderID uuid.UUID)
	RemoveRiderOrder(ctx context.Context, riderID, orderID uuid.UUID)
}

// SurgeLookup optionally returns the current surge multiplier for a restaurant cell.
type SurgeLookup interface {
	MultiplierForLocation(ctx context.Context, pt geo.Point) float64
}

// DeliveryRateLookup optionally returns the dynamic delivery rate in paise per km.
type DeliveryRateLookup interface {
	GetDeliveryRatePerKMPaise(ctx context.Context) int64
}

// LocationLookup optionally retrieves a rider's current cached location from Redis.
type LocationLookup interface {
	GetRiderLocation(ctx context.Context, riderID uuid.UUID) (lat, lng float64, lastSeenAt *time.Time, ok bool)
}

// ETALookup optionally computes the live ETA payload for an order response.
type ETALookup interface {
	ComputeOrderETA(ctx context.Context, o *OrderDTO) *ETADTO
}

// NormalizedCreateRequest is the canonical DTO produced after lenient alias mapping.
type NormalizedCreateRequest struct {
	RestaurantID  uuid.UUID        `json:"restaurant_id"`
	Items         []NormalizedItem `json:"items"`
	Dropoff       *geo.Point       `json:"dropoff,omitempty"`
	FallbackTotal *int64           `json:"fallback_total_paise,omitempty"`
}

// NormalizedItem is a canonical order line item before catalog pricing.
type NormalizedItem struct {
	MenuItemID  *uuid.UUID `json:"menu_item_id,omitempty"`
	Name        string     `json:"name"`
	Quantity    int        `json:"quantity"`
	ClientPaise *int64     `json:"client_price_paise,omitempty"`
}

// Fingerprint returns a stable SHA-256 hash of the normalized request.
func (r NormalizedCreateRequest) Fingerprint() ([]byte, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// ParseLenientCreateRequest decodes POST /api/orders accepting all documented aliases (§6.4).
func ParseLenientCreateRequest(raw []byte) (NormalizedCreateRequest, *httpapi.APIError) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return NormalizedCreateRequest{}, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Request body is required", nil)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return NormalizedCreateRequest{}, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Invalid JSON body", nil)
	}

	var issues []httpapi.ValidationIssue
	var req NormalizedCreateRequest

	// restaurant_id (alias: restaurantId)
	restStr := firstString(m, "restaurant_id", "restaurantId")
	if restStr == "" {
		issues = append(issues, httpapi.ValidationIssue{Field: "restaurant_id", Issue: "required"})
	} else {
		id, err := uuid.Parse(restStr)
		if err != nil {
			issues = append(issues, httpapi.ValidationIssue{Field: "restaurant_id", Issue: "must be a valid UUID"})
		} else {
			req.RestaurantID = id
		}
	}

	// dropoff (aliases: delivery_location, delivery, location, address)
	if locMap := firstMap(m, "dropoff", "delivery_location", "delivery", "location", "address"); locMap != nil {
		pt, ok := extractPoint(locMap)
		if !ok || !pt.Valid() {
			issues = append(issues, httpapi.ValidationIssue{Field: "dropoff", Issue: "must contain valid lat and lng"})
		} else {
			req.Dropoff = &pt
		}
	}

	// items
	if rawItems, ok := m["items"]; ok && rawItems != nil {
		arr, ok := rawItems.([]any)
		if !ok {
			issues = append(issues, httpapi.ValidationIssue{Field: "items", Issue: "must be an array"})
		} else {
			for i, elem := range arr {
				im, ok := elem.(map[string]any)
				if !ok {
					issues = append(issues, httpapi.ValidationIssue{Field: fmt.Sprintf("items[%d]", i), Issue: "must be an object"})
					continue
				}
				var item NormalizedItem
				if idStr := firstString(im, "menu_item_id", "item_id", "id"); idStr != "" {
					if uid, err := uuid.Parse(idStr); err == nil {
						item.MenuItemID = &uid
					}
				}
				item.Name = firstString(im, "name", "title")
				if item.Name == "" {
					item.Name = "Item"
				}
				qty := 1
				if q, found := firstInt(im, "quantity", "qty"); found {
					qty = q
				}
				if qty < 1 || qty > 100 {
					issues = append(issues, httpapi.ValidationIssue{Field: fmt.Sprintf("items[%d].quantity", i), Issue: "must be between 1 and 100"})
					continue
				}
				item.Quantity = qty

				if p, found, err := firstPaise(im, "price", "unit_price", "amount"); found {
					if err != nil {
						issues = append(issues, httpapi.ValidationIssue{Field: fmt.Sprintf("items[%d].price", i), Issue: err.Error()})
						continue
					}
					item.ClientPaise = &p
				}
				req.Items = append(req.Items, item)
			}
		}
	}

	// Fallback top-level total/amount for eval mode when no items are supplied.
	if len(req.Items) == 0 {
		if p, found, err := firstPaise(m, "total", "amount"); found {
			if err != nil {
				issues = append(issues, httpapi.ValidationIssue{Field: "total", Issue: err.Error()})
			} else {
				req.FallbackTotal = &p
			}
		}
	}

	if len(req.Items) == 0 && req.FallbackTotal == nil {
		issues = append(issues, httpapi.ValidationIssue{Field: "items", Issue: "provide at least one item or a positive total"})
	}

	if len(issues) > 0 {
		return NormalizedCreateRequest{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "Request validation failed", issues)
	}
	return req, nil
}

// ParseStatusRequest decodes POST /api/orders/:id/status leniently.
func ParseStatusRequest(raw []byte) (status string, reason string, apiErr *httpapi.APIError) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", "", httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Request body is required", nil)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", "", httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Invalid JSON body", nil)
	}
	rawStatus := firstString(m, "status")
	if rawStatus == "" {
		return "", "", httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "status is required", []httpapi.ValidationIssue{{Field: "status", Issue: "required"}})
	}
	norm, ok := NormalizeStatus(rawStatus)
	if !ok {
		return "", "", httpapi.ErrBadRequest(httpapi.CodeValidationFailed, fmt.Sprintf("unknown order status %q", rawStatus), []httpapi.ValidationIssue{{Field: "status", Issue: "invalid status value"}})
	}
	reason = firstString(m, "reason", "cancel_reason")
	return norm, reason, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func firstMap(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if sub, ok := v.(map[string]any); ok {
				return sub
			}
		}
	}
	return nil
}

func extractPoint(m map[string]any) (geo.Point, bool) {
	lat, okLat := firstFloat(m, "lat", "latitude")
	lng, okLng := firstFloat(m, "lng", "longitude", "lon")
	if !okLat || !okLng {
		return geo.Point{}, false
	}
	return geo.Point{Lat: lat, Lng: lng}, true
}

func firstFloat(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch n := v.(type) {
			case json.Number:
				f, err := n.Float64()
				if err == nil {
					return f, true
				}
			case float64:
				return n, true
			case int:
				return float64(n), true
			case int64:
				return float64(n), true
			}
		}
	}
	return 0, false
}

func firstInt(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch n := v.(type) {
			case json.Number:
				i, err := n.Int64()
				if err == nil {
					return int(i), true
				}
				f, err := n.Float64()
				if err == nil && math.Trunc(f) == f {
					return int(f), true
				}
			case float64:
				if math.Trunc(n) == n {
					return int(n), true
				}
			case int:
				return n, true
			}
		}
	}
	return 0, false
}

func firstPaise(m map[string]any, keys ...string) (int64, bool, error) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			var s string
			switch n := v.(type) {
			case json.Number:
				s = n.String()
			case string:
				s = n
			case float64:
				s = fmt.Sprintf("%.2f", n)
			default:
				return 0, true, fmt.Errorf("must be a number")
			}
			p, err := httpapi.ParseRupeesToPaise(s)
			if err != nil {
				return 0, true, err
			}
			return p, true, nil
		}
	}
	return 0, false, nil
}

// --- Public Order DTOs (§6.3) ---

type OrderItemDTO struct {
	MenuItemID string  `json:"menu_item_id,omitempty"`
	Name       string  `json:"name"`
	Quantity   int     `json:"quantity"`
	UnitPrice  float64 `json:"unit_price"`
}

type RiderSummaryDTO struct {
	ID         string     `json:"id"`
	Lat        *float64   `json:"lat,omitempty"`
	Lng        *float64   `json:"lng,omitempty"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
}

type ETADTO struct {
	Seconds    int       `json:"seconds"`
	At         time.Time `json:"at"`
	Phase      string    `json:"phase"`
	DistanceM  int       `json:"distance_m,omitempty"`
	Confidence string    `json:"confidence"`
}

type TimelineEventDTO struct {
	Kind  string         `json:"kind"`
	From  string         `json:"from,omitempty"`
	To    string         `json:"to,omitempty"`
	At    time.Time      `json:"at"`
	Actor string         `json:"actor,omitempty"`
	Data  map[string]any `json:"data,omitempty"`
}

type OrderDTO struct {
	ID                 string             `json:"id"`
	Status             string             `json:"status"`
	Total              float64            `json:"total"`
	Currency           string             `json:"currency"`
	Subtotal           float64            `json:"subtotal"`
	DeliveryFee        float64            `json:"delivery_fee"`
	Tax                float64            `json:"tax"`
	TaxRate            float64            `json:"tax_rate"`
	SurgeMultiplier    float64            `json:"surge_multiplier"`
	PaymentStatus      string             `json:"payment_status"`
	DispatchStatus     string             `json:"dispatch_status"`
	CustomerID         string             `json:"customer_id"`
	RestaurantID       string             `json:"restaurant_id"`
	RiderID            string             `json:"rider_id,omitempty"`
	CancelReason       string             `json:"cancel_reason,omitempty"`
	Items              []OrderItemDTO     `json:"items"`
	Pickup             geo.Point          `json:"pickup"`
	Dropoff            geo.Point          `json:"dropoff"`
	Rider              *RiderSummaryDTO   `json:"rider,omitempty"`
	ETA                *ETADTO            `json:"eta,omitempty"`
	PromisedDeliveryAt time.Time          `json:"promised_delivery_at"`
	PrepEstimateS      int                `json:"prep_estimate_s"`
	Timeline           []TimelineEventDTO `json:"timeline"`
	CreatedAt          time.Time          `json:"created_at"`
	PaidAt             *time.Time         `json:"paid_at,omitempty"`
	AcceptedAt         *time.Time         `json:"accepted_at,omitempty"`
	ReadyAt            *time.Time         `json:"ready_at,omitempty"`
	AssignedAt         *time.Time         `json:"assigned_at,omitempty"`
	PickedUpAt         *time.Time         `json:"picked_up_at,omitempty"`
	DeliveredAt        *time.Time         `json:"delivered_at,omitempty"`
	CancelledAt        *time.Time         `json:"cancelled_at,omitempty"`
	UpdatedAt          time.Time          `json:"updated_at"`
}
