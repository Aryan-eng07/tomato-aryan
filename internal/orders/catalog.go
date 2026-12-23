package orders

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/httpapi"
)

// RestaurantDTO represents a public restaurant listing entry.
type RestaurantDTO struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Lat           float64 `json:"lat"`
	Lng           float64 `json:"lng"`
	PrepEstimateS int     `json:"prep_estimate_s"`
}

// MenuItemDTO represents an available menu item for a restaurant.
type MenuItemDTO struct {
	ID           string  `json:"id"`
	RestaurantID string  `json:"restaurant_id"`
	Name         string  `json:"name"`
	Price        float64 `json:"price"`
	Available    bool    `json:"available"`
}

// ListRestaurants returns restaurants joined with their display name from users.
func (s *Service) ListRestaurants(ctx context.Context, limit int) ([]RestaurantDTO, *httpapi.APIError) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, u.display_name, r.lat, r.lng, r.prep_estimate_s
		FROM restaurants r
		JOIN users u ON u.id = r.id
		ORDER BY u.created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	defer rows.Close()

	list := make([]RestaurantDTO, 0)
	for rows.Next() {
		var rid uuid.UUID
		var d RestaurantDTO
		if err := rows.Scan(&rid, &d.Name, &d.Lat, &d.Lng, &d.PrepEstimateS); err != nil {
			return nil, httpapi.ErrInternal()
		}
		d.ID = rid.String()
		list = append(list, d)
	}
	return list, nil
}

// ListRestaurantMenu returns available menu items for the given restaurant UUID.
func (s *Service) ListRestaurantMenu(ctx context.Context, restaurantID uuid.UUID) ([]MenuItemDTO, *httpapi.APIError) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM restaurants WHERE id = $1)`, restaurantID).Scan(&exists); err != nil {
		return nil, httpapi.ErrInternal()
	}
	if !exists {
		return nil, httpapi.ErrNotFound(httpapi.CodeNotFound, "Restaurant not found")
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, restaurant_id, name, price_paise, available
		FROM menu_items
		WHERE restaurant_id = $1 AND available = true
		ORDER BY created_at ASC, name ASC
	`, restaurantID)
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	defer rows.Close()

	items := make([]MenuItemDTO, 0)
	for rows.Next() {
		var id, rid uuid.UUID
		var paise int64
		var m MenuItemDTO
		if err := rows.Scan(&id, &rid, &m.Name, &paise, &m.Available); err != nil {
			return nil, httpapi.ErrInternal()
		}
		m.ID = id.String()
		m.RestaurantID = rid.String()
		m.Price = httpapi.PaiseToRupees(paise)
		items = append(items, m)
	}
	return items, nil
}

// CreateMenuItem inserts a new available menu item for the given restaurant.
func (s *Service) CreateMenuItem(ctx context.Context, restaurantID uuid.UUID, name string, pricePaise int64, available bool) (MenuItemDTO, *httpapi.APIError) {
	name = strings.TrimSpace(name)
	if name == "" {
		return MenuItemDTO{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "item name is required", nil)
	}
	if pricePaise <= 0 {
		return MenuItemDTO{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "price must be greater than zero", nil)
	}

	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM restaurants WHERE id = $1)`, restaurantID).Scan(&exists); err != nil {
		return MenuItemDTO{}, httpapi.ErrInternal()
	}
	if !exists {
		return MenuItemDTO{}, httpapi.ErrNotFound(httpapi.CodeNotFound, "Restaurant not found")
	}

	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		INSERT INTO menu_items (restaurant_id, name, price_paise, available)
		VALUES ($1, $2, $3, $4)
		RETURNING id
	`, restaurantID, name, pricePaise, available).Scan(&id)
	if err != nil {
		return MenuItemDTO{}, httpapi.ErrInternal()
	}

	return MenuItemDTO{
		ID:           id.String(),
		RestaurantID: restaurantID.String(),
		Name:         name,
		Price:        httpapi.PaiseToRupees(pricePaise),
		Available:    available,
	}, nil
}

// DeleteMenuItem removes a menu item owned by the given restaurant.
func (s *Service) DeleteMenuItem(ctx context.Context, restaurantID, itemID uuid.UUID) *httpapi.APIError {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM menu_items WHERE id = $1 AND restaurant_id = $2
	`, itemID, restaurantID)
	if err != nil {
		return httpapi.ErrInternal()
	}
	if tag.RowsAffected() == 0 {
		return httpapi.ErrNotFound(httpapi.CodeNotFound, "Menu item not found")
	}
	return nil
}

// RestaurantSummaryDTO holds aggregate order and revenue metrics for a restaurant.
type RestaurantSummaryDTO struct {
	RestaurantID     string  `json:"restaurant_id"`
	TotalOrders      int     `json:"total_orders"`
	ActiveOrders     int     `json:"active_orders"`
	DeliveredOrders  int     `json:"delivered_orders"`
	CancelledOrders  int     `json:"cancelled_orders"`
	Orders24H        int     `json:"orders_24h"`
	TotalRevenue     float64 `json:"total_revenue"`
	DeliveredRevenue float64 `json:"delivered_revenue"`
	Revenue24H       float64 `json:"revenue_24h"`
}

// GetRestaurantSummary computes live order counts and revenue totals directly from PostgreSQL.
func (s *Service) GetRestaurantSummary(ctx context.Context, restaurantID uuid.UUID) (RestaurantSummaryDTO, *httpapi.APIError) {
	var sum RestaurantSummaryDTO
	sum.RestaurantID = restaurantID.String()

	var totalPaise, deliveredPaise, rev24hPaise int64
	err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE status NOT IN ('DELIVERED','CANCELLED')),
			COUNT(*) FILTER (WHERE status = 'DELIVERED'),
			COUNT(*) FILTER (WHERE status = 'CANCELLED'),
			COUNT(*) FILTER (WHERE created_at >= now() - interval '24 hours'),
			COALESCE(SUM(total_paise) FILTER (WHERE status <> 'CANCELLED'), 0),
			COALESCE(SUM(total_paise) FILTER (WHERE status = 'DELIVERED'), 0),
			COALESCE(SUM(total_paise) FILTER (WHERE status <> 'CANCELLED' AND created_at >= now() - interval '24 hours'), 0)
		FROM orders
		WHERE restaurant_id = $1
	`, restaurantID).Scan(
		&sum.TotalOrders,
		&sum.ActiveOrders,
		&sum.DeliveredOrders,
		&sum.CancelledOrders,
		&sum.Orders24H,
		&totalPaise,
		&deliveredPaise,
		&rev24hPaise,
	)
	if err != nil {
		return RestaurantSummaryDTO{}, httpapi.ErrInternal()
	}

	sum.TotalRevenue = httpapi.PaiseToRupees(totalPaise)
	sum.DeliveredRevenue = httpapi.PaiseToRupees(deliveredPaise)
	sum.Revenue24H = httpapi.PaiseToRupees(rev24hPaise)
	return sum, nil
}
