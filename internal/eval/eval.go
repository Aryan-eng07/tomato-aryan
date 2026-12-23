package eval

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/db"
	"github.com/tomato-live/tomato/internal/platform/geo"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
)

// NearLocation describes the anchor coordinate for generated eval actors.
type NearLocation struct {
	Lat float64 `json:"lat" minimum:"-90" maximum:"90"`
	Lng float64 `json:"lng" minimum:"-180" maximum:"180"`
}

type ActorsRequest struct {
	Body struct {
		Riders        int           `json:"riders" minimum:"0" maximum:"500"`
		Restaurants   int           `json:"restaurants" minimum:"0" maximum:"200"`
		Customers     int           `json:"customers" minimum:"0" maximum:"1000"`
		Near          *NearLocation `json:"near,omitempty"`
		RiderCapacity int           `json:"rider_capacity,omitempty" minimum:"1" maximum:"10"`
	}
}

type RiderActor struct {
	ID       string  `json:"id"`
	Token    string  `json:"token"`
	Capacity int     `json:"capacity"`
	Lat      float64 `json:"lat"`
	Lng      float64 `json:"lng"`
}

type RestaurantActor struct {
	ID    string  `json:"id"`
	Token string  `json:"token"`
	Lat   float64 `json:"lat"`
	Lng   float64 `json:"lng"`
}

type CustomerActor struct {
	ID    string  `json:"id"`
	Token string  `json:"token"`
	Lat   float64 `json:"lat"`
	Lng   float64 `json:"lng"`
}

type ActorsResponse struct {
	Body struct {
		Riders      []RiderActor      `json:"riders"`
		Restaurants []RestaurantActor `json:"restaurants"`
		Customers   []CustomerActor   `json:"customers"`
	}
}

// RegisterRoutes mounts POST /api/eval/actors. When EVAL_ENDPOINTS_ENABLED=false,
// the handler returns 404.
func RegisterRoutes(api huma.API, cfg config.Config, pool *pgxpool.Pool, rdb *goredis.Client, authSvc *auth.Service) {
	huma.Register(api, huma.Operation{
		OperationID: "eval-create-actors",
		Method:      http.MethodPost,
		Path:        "/api/eval/actors",
		Summary:     "Create evaluation riders, restaurants, and customers (eval mode only)",
		Tags:        []string{"Eval"},
	}, func(ctx context.Context, input *ActorsRequest) (*ActorsResponse, error) {
		if !cfg.EvalEndpointsEnabled {
			return nil, httpapi.ErrNotFound(httpapi.CodeNotFound, "Eval endpoints are disabled")
		}

		near := geo.Point{Lat: 12.9716, Lng: 77.5946}
		if input.Body.Near != nil {
			near = geo.Point{Lat: input.Body.Near.Lat, Lng: input.Body.Near.Lng}
		}
		if !near.Valid() {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "near coordinates out of bounds", nil)
		}
		capacity := input.Body.RiderCapacity
		if capacity <= 0 {
			capacity = 2
		}

		riders := make([]RiderActor, 0, input.Body.Riders)
		restaurants := make([]RestaurantActor, 0, input.Body.Restaurants)
		customers := make([]CustomerActor, 0, input.Body.Customers)

		now := time.Now().UTC()
		presence := "OFFLINE"
		var presenceAt *time.Time
		if cfg.EvalRidersStartOnline {
			presence = "ONLINE"
			presenceAt = &now
		}

		err := db.InTx(ctx, pool, func(tx *db.Tx) error {
			for i := 0; i < input.Body.Restaurants; i++ {
				id := uuid.New()
				name := fmt.Sprintf("Eval Restaurant %d", i+1)
				if _, err := tx.Exec(ctx, `
					INSERT INTO users (id, role, email, password_hash, display_name)
					VALUES ($1, 'RESTAURANT', NULL, NULL, $2)
				`, id, name); err != nil {
					return err
				}
				// Restaurants sit exactly at `near` so nearest-rider checks are deterministic.
				if _, err := tx.Exec(ctx, `
					INSERT INTO restaurants (id, lat, lng, prep_estimate_s)
					VALUES ($1, $2, $3, $4)
				`, id, near.Lat, near.Lng, cfg.EvalPrepSeconds); err != nil {
					return err
				}
				tok, err := authSvc.MintToken(id, auth.RoleRestaurant, "")
				if err != nil {
					return err
				}
				restaurants = append(restaurants, RestaurantActor{
					ID:    id.String(),
					Token: tok,
					Lat:   near.Lat,
					Lng:   near.Lng,
				})
			}

			for i := 0; i < input.Body.Customers; i++ {
				id := uuid.New()
				name := fmt.Sprintf("Eval Customer %d", i+1)
				// Place customers 1.5–2.5 km from `near`.
				dist := 1500.0 + rand.Float64()*1000.0
				brng := rand.Float64() * 360.0
				pt := geo.OffsetMeters(near, dist, brng)

				if _, err := tx.Exec(ctx, `
					INSERT INTO users (id, role, email, password_hash, display_name)
					VALUES ($1, 'CUSTOMER', NULL, NULL, $2)
				`, id, name); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO customers (id, default_lat, default_lng)
					VALUES ($1, $2, $3)
				`, id, pt.Lat, pt.Lng); err != nil {
					return err
				}
				tok, err := authSvc.MintToken(id, auth.RoleCustomer, "")
				if err != nil {
					return err
				}
				customers = append(customers, CustomerActor{
					ID:    id.String(),
					Token: tok,
					Lat:   pt.Lat,
					Lng:   pt.Lng,
				})
			}

			for i := 0; i < input.Body.Riders; i++ {
				id := uuid.New()
				name := fmt.Sprintf("Eval Rider %d", i+1)
				if _, err := tx.Exec(ctx, `
					INSERT INTO users (id, role, email, password_hash, display_name)
					VALUES ($1, 'RIDER', NULL, NULL, $2)
				`, id, name); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO riders (id, capacity, active_load, presence, presence_changed_at)
					VALUES ($1, $2, 0, $3, $4)
				`, id, capacity, presence, presenceAt); err != nil {
					return err
				}
				tok, err := authSvc.MintToken(id, auth.RoleRider, "")
				if err != nil {
					return err
				}
				riders = append(riders, RiderActor{
					ID:       id.String(),
					Token:    tok,
					Capacity: capacity,
					Lat:      near.Lat,
					Lng:      near.Lng,
				})
			}
			return nil
		})
		if err != nil {
			return nil, httpapi.ErrInternal()
		}

		// Optional backup switch: seed riders online in Redis immediately at `near`.
		if cfg.EvalRidersStartOnline && rdb != nil && len(riders) > 0 {
			pipe := rdb.Pipeline()
			tsMs := now.UnixMilli()
			for _, rd := range riders {
				pipe.GeoAdd(ctx, rds.KeyRiderGeo, &goredis.GeoLocation{
					Name:      rd.ID,
					Longitude: rd.Lng,
					Latitude:  rd.Lat,
				})
				pipe.ZAdd(ctx, rds.KeyRiderSeen, goredis.Z{
					Score:  float64(tsMs),
					Member: rd.ID,
				})
				pipe.HSet(ctx, rds.KeyRiderLoc(rd.ID),
					"lat", rd.Lat, "lng", rd.Lng, "ts", tsMs, "heading", 0, "speed_kmh", 0,
				)
			}
			_, _ = pipe.Exec(ctx)
		}

		resp := &ActorsResponse{}
		resp.Body.Riders = riders
		resp.Body.Restaurants = restaurants
		resp.Body.Customers = customers
		return resp, nil
	})
}
