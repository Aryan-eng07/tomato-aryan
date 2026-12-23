package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/db"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/jobs"
	"github.com/tomato-live/tomato/internal/platform/metrics"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
	"github.com/tomato-live/tomato/internal/riders"
)

// AssignPublisher notifies tracking when an offer is accepted or released.
type AssignPublisher interface {
	SyncOrderTrack(ctx context.Context, orderID uuid.UUID)
	AddRiderOrder(ctx context.Context, riderID, orderID uuid.UUID)
	RemoveRiderOrder(ctx context.Context, riderID, orderID uuid.UUID)
	PublishAssigned(ctx context.Context, orderID, riderID uuid.UUID, at time.Time)
	PublishReleased(ctx context.Context, orderID, riderID uuid.UUID, at time.Time)
}

// Service implements concurrency-safe dispatch, offers, expiry, sweepers, and reconciliation.
// Every transaction strictly acquires locks in order: orders -> dispatch_offers -> riders.
type Service struct {
	cfg      config.Config
	pool     *pgxpool.Pool
	rdb      *goredis.Client
	enqueuer jobs.Enqueuer
	orderSvc *orders.Service
	surge    *SurgeService
	clk      clock.Clock
	pub      AssignPublisher
	metrics  *metrics.Metrics
	log      *slog.Logger
}

func NewService(
	cfg config.Config,
	pool *pgxpool.Pool,
	rdb *goredis.Client,
	enqueuer jobs.Enqueuer,
	orderSvc *orders.Service,
	surge *SurgeService,
	clk clock.Clock,
	m *metrics.Metrics,
	log *slog.Logger,
) *Service {
	if clk == nil {
		clk = clock.RealClock{}
	}
	if enqueuer == nil {
		enqueuer = jobs.NoopEnqueuer{}
	}
	return &Service{
		cfg:      cfg,
		pool:     pool,
		rdb:      rdb,
		enqueuer: enqueuer,
		orderSvc: orderSvc,
		surge:    surge,
		clk:      clk,
		metrics:  m,
		log:      log,
	}
}

func (s *Service) SetAssignPublisher(p AssignPublisher) { s.pub = p }

type candidate struct {
	riderID          uuid.UUID
	rawDistM         float64
	effectiveDistM   float64
	capacity         int
	activeLoad       int
	batchWithOrderID *uuid.UUID
	stops            []RouteStop
}

// DispatchOrder finds the nearest eligible online rider for a READY order and creates a PENDING offer.
// Returns snoozeDuration > 0 when no candidate is available so River snoozes without burning attempts.
func (s *Service) DispatchOrder(ctx context.Context, orderID uuid.UUID, round int) (time.Duration, error) {
	// Fast unlocked read: duplicate dispatch jobs are harmless no-ops.
	var (
		status     string
		riderID    *uuid.UUID
		pickup     geo.Point
		dropoff    geo.Point
		readyAt    *time.Time
		hasPending bool
	)
	err := s.pool.QueryRow(ctx, `
		SELECT o.status, o.rider_id, r.lat, r.lng, o.dropoff_lat, o.dropoff_lng, o.ready_at,
			EXISTS(SELECT 1 FROM dispatch_offers f WHERE f.order_id = o.id AND f.status = 'PENDING')
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = $1
	`, orderID).Scan(&status, &riderID, &pickup.Lat, &pickup.Lng, &dropoff.Lat, &dropoff.Lng, &readyAt, &hasPending)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if status != orders.StatusReady || riderID != nil || hasPending {
		return 0, nil
	}

	surgeLevel := SurgeNormal
	isSurge := false
	if s.surge != nil && s.cfg.SurgeEnabled {
		surgeLevel = s.surge.LevelForLocation(ctx, pickup)
		isSurge = surgeLevel == SurgeHigh
	}

	radiusKM := RadiusForRound(s.cfg.DispatchRadiiKM, round, isSurge)

	// Step 1: GEOSEARCH nearby riders.
	geoRes, err := s.rdb.GeoSearchLocation(ctx, rds.KeyRiderGeo, &goredis.GeoSearchLocationQuery{
		GeoSearchQuery: goredis.GeoSearchQuery{
			Longitude:  pickup.Lng,
			Latitude:   pickup.Lat,
			Radius:     radiusKM,
			RadiusUnit: "km",
			Sort:       "ASC",
			Count:      50,
		},
		WithDist:  true,
		WithCoord: true,
	}).Result()
	if err != nil {
		return 0, fmt.Errorf("geosearch riders: %w", err)
	}

	if len(geoRes) == 0 {
		return s.handleNoCandidates(ctx, orderID, pickup, round)
	}

	// Step 2: Never trust a stale GEO member — filter strictly on rider:seen >= now - 60s.
	now := s.clk.Now()
	cutoffMs := float64(now.Add(-s.cfg.RiderOfflineAfter).UnixMilli())

	pipe := s.rdb.Pipeline()
	scoreCmds := make([]*goredis.FloatCmd, len(geoRes))
	for i, loc := range geoRes {
		scoreCmds[i] = pipe.ZScore(ctx, rds.KeyRiderSeen, loc.Name)
	}
	_, _ = pipe.Exec(ctx)

	distByID := make(map[uuid.UUID]float64, len(geoRes))
	posByID := make(map[uuid.UUID]geo.Point, len(geoRes))
	freshIDs := make([]uuid.UUID, 0, len(geoRes))
	for i, loc := range geoRes {
		sc, err := scoreCmds[i].Result()
		if err != nil || sc < cutoffMs {
			continue
		}
		uid, err := uuid.Parse(loc.Name)
		if err != nil {
			continue
		}
		distM := loc.Dist * 1000.0
		distByID[uid] = distM
		posByID[uid] = geo.Point{Lat: loc.Latitude, Lng: loc.Longitude}
		freshIDs = append(freshIDs, uid)
	}
	if len(freshIDs) == 0 {
		return s.handleNoCandidates(ctx, orderID, pickup, round)
	}

	// Step 3: Exclude riders offered this order within DispatchExcludeWindow (EXPIRED/REJECTED),
	// and filter by active_load < capacity and no existing PENDING offer.
	excludeSince := now.Add(-s.cfg.DispatchExcludeWindow)
	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.capacity, r.active_load
		FROM riders r
		WHERE r.id = ANY($1)
			AND r.active_load < r.capacity
			AND NOT EXISTS (
				SELECT 1 FROM dispatch_offers f
				WHERE f.rider_id = r.id AND f.status = 'PENDING'
			)
			AND NOT EXISTS (
				SELECT 1 FROM dispatch_offers f
				WHERE f.rider_id = r.id
					AND f.order_id = $2
					AND f.status IN ('EXPIRED','REJECTED')
					AND f.responded_at >= $3
			)
	`, freshIDs, orderID, excludeSince)
	if err != nil {
		return 0, err
	}
	candidates := make([]candidate, 0, len(freshIDs))
	for rows.Next() {
		var rid uuid.UUID
		var capVal, load int
		if rows.Scan(&rid, &capVal, &load) == nil {
			d := distByID[rid]
			candidates = append(candidates, candidate{
				riderID:        rid,
				rawDistM:       d,
				effectiveDistM: EffectiveDistanceM(d, 0),
				capacity:       capVal,
				activeLoad:     load,
			})
		}
	}
	rows.Close()

	if len(candidates) == 0 {
		return s.handleNoCandidates(ctx, orderID, pickup, round)
	}

	// Step 4: Optional batching bonus for riders with active_load = 1 and spare capacity.
	if s.cfg.BatchingEnabled {
		for i := range candidates {
			c := &candidates[i]
			if c.activeLoad != 1 || c.activeLoad >= c.capacity {
				continue
			}
			var existing ActiveOrderRef
			err := s.pool.QueryRow(ctx, `
				SELECT o.id, o.status, r.lat, r.lng, o.dropoff_lat, o.dropoff_lng
				FROM orders o
				JOIN restaurants r ON r.id = o.restaurant_id
				WHERE o.rider_id = $1 AND o.status IN ('READY','PICKED_UP')
				LIMIT 1
			`, c.riderID).Scan(&existing.OrderID, &existing.Status, &existing.Pickup.Lat, &existing.Pickup.Lng, &existing.Dropoff.Lat, &existing.Dropoff.Lng)
			if err != nil {
				continue
			}
			plan := EvaluateBatch(posByID[c.riderID], existing, orderID, pickup, dropoff, isSurge)
			if plan.Eligible {
				bid := plan.BatchWithOrderID
				c.batchWithOrderID = &bid
				c.stops = plan.Stops
				c.effectiveDistM = EffectiveDistanceM(c.rawDistM, plan.BonusM)
			}
		}
	}

	// Nearest-first (with capped batching bonus).
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].effectiveDistM < candidates[j].effectiveDistM
	})
	if len(candidates) > 5 {
		candidates = candidates[:5]
	}

	// Step 5: Try creating an offer for the top 5 candidates.
	for _, c := range candidates {
		created, offerID, err := s.tryCreateOffer(ctx, orderID, c, round, surgeLevel, readyAt)
		if err != nil {
			return 0, err
		}
		if created {
			if s.log != nil {
				s.log.Info("dispatch offer created",
					"order_id", orderID.String(),
					"rider_id", c.riderID.String(),
					"offer_id", offerID.String(),
					"round", round,
					"pickup_distance_m", int(c.rawDistM),
					"surge_level", surgeLevel,
				)
			}
			return 0, nil
		}
		if s.metrics != nil {
			s.metrics.RiderPendingConflict.Inc()
		}
	}

	return s.handleNoCandidates(ctx, orderID, pickup, round)
}

func (s *Service) tryCreateOffer(ctx context.Context, orderID uuid.UUID, c candidate, round int, surgeLevel string, readyAt *time.Time) (bool, uuid.UUID, error) {
	var created bool
	var offerID uuid.UUID
	var expiresAt time.Time

	err := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		// Lock 1: orders
		var status string
		var riderID *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT status, rider_id FROM orders WHERE id = $1 FOR UPDATE
		`, orderID).Scan(&status, &riderID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if status != orders.StatusReady || riderID != nil {
			return nil
		}

		// DB clock sets expires_at so deadline checks never depend on worker wall clock.
		var batchArg any
		if c.batchWithOrderID != nil {
			batchArg = *c.batchWithOrderID
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO dispatch_offers (
				order_id, rider_id, status, round, pickup_distance_m,
				batch_with_order_id, surge_level, expires_at
			) VALUES (
				$1, $2, 'PENDING', $3, $4,
				$5, $6, now() + make_interval(secs => $7)
			)
			ON CONFLICT DO NOTHING
			RETURNING id, expires_at
		`, orderID, c.riderID, round, int(c.rawDistM), batchArg, surgeLevel, s.cfg.OfferTTL.Seconds()).Scan(&offerID, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			// Conflict on offers_one_pending_per_order or offers_one_pending_per_rider.
			return nil
		}
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE orders SET dispatch_status = 'OFFERED', dispatch_round = $2, updated_at = now()
			WHERE id = $1
		`, orderID, round); err != nil {
			return err
		}

		dataBytes, _ := json.Marshal(map[string]any{
			"offer_id":          offerID.String(),
			"rider_id":          c.riderID.String(),
			"round":             round,
			"pickup_distance_m": int(c.rawDistM),
			"surge_level":       surgeLevel,
			"batched":           c.batchWithOrderID != nil,
		})
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, actor_role, data)
			VALUES ($1, 'OFFER_CREATED', 'system', $2::jsonb)
		`, orderID, dataBytes); err != nil {
			return err
		}

		// Transactional expiry job scheduled exactly at DB expires_at.
		if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.ExpireOfferArgs{
			OfferID: offerID,
		}, &river.InsertOpts{
			Queue:       jobs.QueueDispatch,
			ScheduledAt: expiresAt,
			MaxAttempts: 5,
		}); err != nil {
			return fmt.Errorf("enqueue expire_offer: %w", err)
		}

		created = true

		rid := c.riderID
		stops := c.stops
		batchID := ""
		if c.batchWithOrderID != nil {
			batchID = c.batchWithOrderID.String()
		}
		tx.AfterCommit(func(postCtx context.Context) {
			if s.metrics != nil {
				s.metrics.OffersByOutcome.WithLabelValues("CREATED").Inc()
				if round == 0 && readyAt != nil {
					s.metrics.DispatchReadyToOffer.Observe(time.Since(*readyAt).Seconds())
				}
			}
			// Remove from waiting GEO set while an offer is in flight.
			_ = s.rdb.ZRem(postCtx, rds.KeyDispatchWait, orderID.String()).Err()
			// Optional push notification on rider SSE offer stream.
			if payload, err := json.Marshal(riders.OfferDTO{
				OfferID:          offerID.String(),
				OrderID:          orderID.String(),
				Status:           "PENDING",
				Round:            round,
				PickupDistanceM:  int(c.rawDistM),
				BatchWithOrderID: batchID,
				SurgeLevel:       surgeLevel,
				ExpiresAt:        expiresAt,
				CreatedAt:        time.Now().UTC(),
			}); err == nil {
				_ = s.rdb.Publish(postCtx, rds.ChannelRider(rid.String()), payload).Err()
			}
			if len(stops) > 0 {
				if sb, err := json.Marshal(stops); err == nil {
					_ = s.rdb.Set(postCtx, rds.KeyRiderStops(rid.String()), sb, 2*time.Hour).Err()
				}
			}
		})
		return nil
	})
	return created, offerID, err
}

func (s *Service) handleNoCandidates(ctx context.Context, orderID uuid.UUID, pickup geo.Point, round int) (time.Duration, error) {
	if s.metrics != nil {
		s.metrics.DispatchNoCandidates.Inc()
	}
	_, _ = s.pool.Exec(ctx, `
		UPDATE orders SET dispatch_status = 'SEARCHING', dispatch_round = $2, updated_at = now()
		WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
	`, orderID, round)
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO order_events (order_id, kind, actor_role, data)
		VALUES ($1, 'NO_RIDERS_IN_RADIUS', 'system', $2::jsonb)
	`, orderID, fmt.Sprintf(`{"round":%d}`, round))

	// Add to dispatch:waiting GEO set so rider_available can wake it immediately.
	_ = s.rdb.GeoAdd(ctx, rds.KeyDispatchWait, &goredis.GeoLocation{
		Name:      orderID.String(),
		Longitude: pickup.Lng,
		Latitude:  pickup.Lat,
	}).Err()

	// Snooze backoff: 1s, 2s, 4s, then 8s.
	switch round {
	case 0:
		return 1 * time.Second, nil
	case 1:
		return 2 * time.Second, nil
	case 2:
		return 4 * time.Second, nil
	default:
		return 8 * time.Second, nil
	}
}

// AcceptOffer enforces the 30s deadline using the PostgreSQL clock and strictly locks
// orders -> dispatch_offers -> riders (§10.3).
func (s *Service) AcceptOffer(ctx context.Context, riderID, offerID uuid.UUID) (*riders.AcceptOfferResult, *httpapi.APIError) {
	var (
		orderID          uuid.UUID
		deferredAPIError *httpapi.APIError
		needCapacityDrop bool
		acceptedNow      bool
	)

	txErr := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		// Step 1: Lock the ORDER first (global lock order: orders -> dispatch_offers -> riders).
		var oStatus string
		var oRiderID *uuid.UUID
		var oReadyAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT o.id, o.status, o.rider_id, o.ready_at
			FROM orders o
			JOIN dispatch_offers f ON f.order_id = o.id
			WHERE f.id = $1 AND f.rider_id = $2
			FOR UPDATE OF o
		`, offerID, riderID).Scan(&orderID, &oStatus, &oRiderID, &oReadyAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpapi.ErrNotFound(httpapi.CodeOfferNotFound, "Offer not found")
			}
			return err
		}

		// Step 2: CAS the offer. The PostgreSQL clock decides the 30s deadline here.
		var casOrderID uuid.UUID
		err = tx.QueryRow(ctx, `
			UPDATE dispatch_offers
			SET status = 'ACCEPTED', responded_at = now()
			WHERE id = $1 AND status = 'PENDING' AND expires_at > now()
			RETURNING order_id
		`, offerID).Scan(&casOrderID)

		if errors.Is(err, pgx.ErrNoRows) {
			var curStatus string
			var pastDeadline bool
			var curRound int
			qErr := tx.QueryRow(ctx, `
				SELECT status, (expires_at <= now()), round
				FROM dispatch_offers
				WHERE id = $1 AND rider_id = $2
				FOR UPDATE
			`, offerID, riderID).Scan(&curStatus, &pastDeadline, &curRound)
			if qErr != nil {
				return httpapi.ErrNotFound(httpapi.CodeOfferNotFound, "Offer not found")
			}
			// Idempotent accept replay.
			if curStatus == "ACCEPTED" {
				return nil
			}
			// Still PENDING but past DB deadline: expire it right now and re-dispatch immediately.
			if curStatus == "PENDING" && pastDeadline {
				if _, err := tx.Exec(ctx, `
					UPDATE dispatch_offers
					SET status = 'EXPIRED', responded_at = now(), close_reason = 'TIMEOUT'
					WHERE id = $1 AND status = 'PENDING'
				`, offerID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE orders
					SET dispatch_status = 'SEARCHING', dispatch_round = dispatch_round + 1, updated_at = now()
					WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
				`, orderID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO order_events (order_id, kind, actor_role, data)
					VALUES ($1, 'OFFER_EXPIRED', 'system', $2::jsonb)
				`, orderID, fmt.Sprintf(`{"offer_id":%q,"reason":"TIMEOUT"}`, offerID.String())); err != nil {
					return err
				}
				if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.DispatchOrderArgs{
					OrderID: orderID,
					Round:   curRound + 1,
				}, nil); err != nil {
					return err
				}
				// Commit the expiry and re-dispatch, then return 409 OFFER_EXPIRED.
				deferredAPIError = httpapi.ErrConflict(httpapi.CodeOfferExpired, "Offer deadline has expired", nil)
				tx.AfterCommit(func(context.Context) {
					if s.metrics != nil {
						s.metrics.OffersByOutcome.WithLabelValues("EXPIRED").Inc()
					}
				})
				return nil
			}
			if curStatus == "EXPIRED" {
				return httpapi.ErrConflict(httpapi.CodeOfferExpired, "Offer has expired", nil)
			}
			return httpapi.ErrConflict(httpapi.CodeOfferNotPending, fmt.Sprintf("Offer is %s", curStatus), map[string]any{"status": curStatus})
		}
		if err != nil {
			return err
		}

		// Step 3: Order row (already locked) must still be READY and unassigned.
		if oStatus != orders.StatusReady || oRiderID != nil {
			return httpapi.ErrConflict(httpapi.CodeOrderNotAvailable, "Order is no longer available for assignment", nil)
		}

		// Step 4: CAS rider capacity (CHECK constraint provides the final backstop).
		var newLoad int
		err = tx.QueryRow(ctx, `
			UPDATE riders
			SET active_load = active_load + 1
			WHERE id = $1 AND active_load < capacity
			RETURNING active_load
		`, riderID).Scan(&newLoad)
		if errors.Is(err, pgx.ErrNoRows) {
			needCapacityDrop = true
			return httpapi.ErrConflict(httpapi.CodeRiderAtCapacity, "Rider is already at maximum active capacity", nil)
		}
		if err != nil {
			return err
		}

		// Step 5: Assign order to rider.
		tag, err := tx.Exec(ctx, `
			UPDATE orders
			SET rider_id = $2, dispatch_status = 'ASSIGNED', assigned_at = now(), updated_at = now(), version = version + 1
			WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
		`, orderID, riderID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return httpapi.ErrConflict(httpapi.CodeOrderNotAvailable, "Order was assigned concurrently", nil)
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, actor_role, actor_id, data)
			VALUES ($1, 'RIDER_ASSIGNED', 'RIDER', $2, $3::jsonb)
		`, orderID, riderID, fmt.Sprintf(`{"offer_id":%q,"active_load":%d}`, offerID.String(), newLoad)); err != nil {
			return err
		}

		acceptedNow = true
		now := s.clk.Now()
		tx.AfterCommit(func(postCtx context.Context) {
			if s.metrics != nil {
				s.metrics.OffersByOutcome.WithLabelValues("ACCEPTED").Inc()
				if oReadyAt != nil {
					s.metrics.DispatchReadyToAsgn.Observe(now.Sub(*oReadyAt).Seconds())
				}
			}
			_ = s.rdb.ZRem(postCtx, rds.KeyDispatchWait, orderID.String()).Err()
			if s.pub != nil {
				s.pub.AddRiderOrder(postCtx, riderID, orderID)
				s.pub.SyncOrderTrack(postCtx, orderID)
				s.pub.PublishAssigned(postCtx, orderID, riderID, now)
			}
		})
		return nil
	})

	// If accept rolled back due to capacity, close the offer and re-dispatch promptly.
	if needCapacityDrop {
		_ = s.closeOfferAndRedispatch(ctx, offerID, "CAPACITY")
	}

	if txErr != nil {
		return nil, httpapi.FromErr(ctx, txErr)
	}
	if deferredAPIError != nil {
		return nil, deferredAPIError
	}

	orderDTO, apiErr := s.orderSvc.LoadOrderDTO(ctx, orderID)
	if apiErr != nil {
		return nil, apiErr
	}
	_ = acceptedNow
	return &riders.AcceptOfferResult{
		OfferID: offerID.String(),
		OrderID: orderID.String(),
		Status:  "ACCEPTED",
		Order:   orderDTO,
	}, nil
}

// ExpireOffer atomically transitions an expired PENDING offer to EXPIRED and re-dispatches (§10.4).
func (s *Service) ExpireOffer(ctx context.Context, offerID uuid.UUID) (bool, error) {
	var expired bool
	err := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		var orderID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT o.id
			FROM orders o
			JOIN dispatch_offers f ON f.order_id = o.id
			WHERE f.id = $1
			FOR UPDATE OF o
		`, offerID).Scan(&orderID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}

		var riderID uuid.UUID
		var round int
		err = tx.QueryRow(ctx, `
			UPDATE dispatch_offers
			SET status = 'EXPIRED', responded_at = now(), close_reason = 'TIMEOUT'
			WHERE id = $1 AND status = 'PENDING' AND expires_at <= now()
			RETURNING rider_id, round
		`, offerID).Scan(&riderID, &round)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // Already accepted, rejected, or cancelled.
		}
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE orders
			SET dispatch_status = 'SEARCHING', dispatch_round = dispatch_round + 1, updated_at = now()
			WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
		`, orderID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, actor_role, data)
			VALUES ($1, 'OFFER_EXPIRED', 'system', $2::jsonb)
		`, orderID, fmt.Sprintf(`{"offer_id":%q,"rider_id":%q,"reason":"TIMEOUT"}`, offerID.String(), riderID.String())); err != nil {
			return err
		}
		if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.DispatchOrderArgs{
			OrderID: orderID,
			Round:   round + 1,
		}, nil); err != nil {
			return err
		}
		if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.RiderAvailableArgs{
			RiderID: riderID,
		}, nil); err != nil {
			return err
		}
		expired = true
		tx.AfterCommit(func(context.Context) {
			if s.metrics != nil {
				s.metrics.OffersByOutcome.WithLabelValues("EXPIRED").Inc()
			}
		})
		return nil
	})
	return expired, err
}

// RejectOffer marks a PENDING offer REJECTED and triggers immediate next-rider dispatch.
func (s *Service) RejectOffer(ctx context.Context, riderID, offerID uuid.UUID) *httpapi.APIError {
	err := db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		var orderID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT o.id
			FROM orders o
			JOIN dispatch_offers f ON f.order_id = o.id
			WHERE f.id = $1 AND f.rider_id = $2
			FOR UPDATE OF o
		`, offerID, riderID).Scan(&orderID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpapi.ErrNotFound(httpapi.CodeOfferNotFound, "Offer not found")
			}
			return err
		}

		var round int
		err = tx.QueryRow(ctx, `
			UPDATE dispatch_offers
			SET status = 'REJECTED', responded_at = now(), close_reason = 'REJECTED'
			WHERE id = $1 AND rider_id = $2 AND status = 'PENDING'
			RETURNING round
		`, offerID, riderID).Scan(&round)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpapi.ErrConflict(httpapi.CodeOfferNotPending, "Offer is no longer pending", nil)
		}
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE orders
			SET dispatch_status = 'SEARCHING', dispatch_round = dispatch_round + 1, updated_at = now()
			WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
		`, orderID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, actor_role, actor_id, data)
			VALUES ($1, 'OFFER_REJECTED', 'RIDER', $2, $3::jsonb)
		`, orderID, riderID, fmt.Sprintf(`{"offer_id":%q}`, offerID.String())); err != nil {
			return err
		}
		if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.DispatchOrderArgs{
			OrderID: orderID,
			Round:   round + 1,
		}, nil); err != nil {
			return err
		}
		if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.RiderAvailableArgs{
			RiderID: riderID,
		}, nil); err != nil {
			return err
		}
		tx.AfterCommit(func(context.Context) {
			if s.metrics != nil {
				s.metrics.OffersByOutcome.WithLabelValues("REJECTED").Inc()
			}
		})
		return nil
	})
	return httpapi.FromErr(ctx, err)
}

func (s *Service) closeOfferAndRedispatch(ctx context.Context, offerID uuid.UUID, reason string) error {
	return db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		var orderID uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT o.id FROM orders o JOIN dispatch_offers f ON f.order_id = o.id WHERE f.id = $1 FOR UPDATE OF o
		`, offerID).Scan(&orderID); err != nil {
			return nil
		}
		var round int
		if err := tx.QueryRow(ctx, `
			UPDATE dispatch_offers
			SET status = 'EXPIRED', responded_at = now(), close_reason = $2
			WHERE id = $1 AND status = 'PENDING'
			RETURNING round
		`, offerID, reason).Scan(&round); err != nil {
			return nil
		}
		_, _ = tx.Exec(ctx, `
			UPDATE orders SET dispatch_status = 'SEARCHING', dispatch_round = dispatch_round + 1, updated_at = now()
			WHERE id = $1 AND status = 'READY' AND rider_id IS NULL
		`, orderID)
		_, _ = tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, actor_role, data)
			VALUES ($1, 'OFFER_EXPIRED', 'system', $2::jsonb)
		`, orderID, fmt.Sprintf(`{"offer_id":%q,"reason":%q}`, offerID.String(), reason))
		return s.enqueuer.InsertTx(ctx, tx.Tx, jobs.DispatchOrderArgs{
			OrderID: orderID,
			Round:   round + 1,
		}, nil)
	})
}

// ExpireRiderPendingOffers implements riders.OfflineOfferHandler.
func (s *Service) ExpireRiderPendingOffers(ctx context.Context, riderID uuid.UUID, reason string) error {
	rows, err := s.pool.Query(ctx, `SELECT id FROM dispatch_offers WHERE rider_id = $1 AND status = 'PENDING'`, riderID)
	if err != nil {
		return err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()

	for _, id := range ids {
		if err := s.closeOfferAndRedispatch(ctx, id, reason); err != nil {
			return err
		}
		if s.metrics != nil {
			s.metrics.OffersByOutcome.WithLabelValues("RIDER_OFFLINE").Inc()
		}
	}
	return nil
}

// ReleaseOrderForOfflineRider releases a READY (unpicked) order back to SEARCHING.
func (s *Service) ReleaseOrderForOfflineRider(ctx context.Context, orderID, riderID uuid.UUID) error {
	return s.ReleaseAndReassign(ctx, orderID, &riderID, "RIDER_OFFLINE")
}

// ReleaseAndReassign releases an assigned READY order (or admin reassign) and immediately queues dispatch.
func (s *Service) ReleaseAndReassign(ctx context.Context, orderID uuid.UUID, expectRiderID *uuid.UUID, reason string) error {
	return db.InTx(ctx, s.pool, func(tx *db.Tx) error {
		var status string
		var curRider *uuid.UUID
		var round int
		err := tx.QueryRow(ctx, `
			SELECT status, rider_id, dispatch_round FROM orders WHERE id = $1 FOR UPDATE
		`, orderID).Scan(&status, &curRider, &round)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpapi.ErrNotFound(httpapi.CodeOrderNotFound, "Order not found")
			}
			return err
		}
		if status != orders.StatusReady {
			return httpapi.ErrConflict(httpapi.CodeInvalidTransition, "Only READY orders can be reassigned", nil)
		}
		if expectRiderID != nil && (curRider == nil || *curRider != *expectRiderID) {
			return nil
		}

		var releasedRider *uuid.UUID
		if curRider != nil {
			releasedRider = curRider
			if _, err := tx.Exec(ctx, `
				UPDATE dispatch_offers
				SET status = 'RELEASED', responded_at = now(), close_reason = $2
				WHERE order_id = $1 AND status = 'ACCEPTED'
			`, orderID, reason); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE riders SET active_load = GREATEST(active_load - 1, 0) WHERE id = $1
			`, *curRider); err != nil {
				return err
			}
		} else {
			_, _ = tx.Exec(ctx, `
				UPDATE dispatch_offers
				SET status = 'CANCELLED', responded_at = now(), close_reason = $2
				WHERE order_id = $1 AND status = 'PENDING'
			`, orderID, reason)
		}

		if _, err := tx.Exec(ctx, `
			UPDATE orders
			SET rider_id = NULL, dispatch_status = 'SEARCHING', dispatch_round = dispatch_round + 1,
				assigned_at = NULL, updated_at = now(), version = version + 1
			WHERE id = $1
		`, orderID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_events (order_id, kind, actor_role, data)
			VALUES ($1, 'RELEASED', 'system', $2::jsonb)
		`, orderID, fmt.Sprintf(`{"reason":%q}`, reason)); err != nil {
			return err
		}
		if err := s.enqueuer.InsertTx(ctx, tx.Tx, jobs.DispatchOrderArgs{
			OrderID: orderID,
			Round:   round + 1,
		}, nil); err != nil {
			return err
		}

		if releasedRider != nil && s.pub != nil {
			rid := *releasedRider
			now := s.clk.Now()
			tx.AfterCommit(func(postCtx context.Context) {
				s.pub.RemoveRiderOrder(postCtx, rid, orderID)
				s.pub.SyncOrderTrack(postCtx, orderID)
				s.pub.PublishReleased(postCtx, orderID, rid, now)
			})
		}
		return nil
	})
}

// DefaultDeliveryRatePerKMPaise is ₹10.00/km when admin has not configured a custom rate.
const DefaultDeliveryRatePerKMPaise int64 = 1000

const (
	offerSpeedMPS      = 20.0 * 1000.0 / 3600.0 // 20 km/h urban average
	offerPickupDwellS  = 90.0
	offerDropoffDwellS = 60.0
)

// GetDeliveryRatePerKMPaise returns the admin-configured dynamic rate per km in paise.
func (s *Service) GetDeliveryRatePerKMPaise(ctx context.Context) int64 {
	if s.rdb == nil {
		return DefaultDeliveryRatePerKMPaise
	}
	raw, err := s.rdb.Get(ctx, rds.KeyDeliveryRatePerKM).Result()
	if err != nil {
		return DefaultDeliveryRatePerKMPaise
	}
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || val <= 0 {
		return DefaultDeliveryRatePerKMPaise
	}
	return val
}

// SetDeliveryRatePerKMPaise persists the dynamic rate per km (in paise) in Redis.
func (s *Service) SetDeliveryRatePerKMPaise(ctx context.Context, paise int64) error {
	if paise <= 0 {
		return errors.New("rate must be positive")
	}
	if s.rdb == nil {
		return errors.New("redis unavailable")
	}
	return s.rdb.Set(ctx, rds.KeyDeliveryRatePerKM, strconv.FormatInt(paise, 10), 0).Err()
}

// GetRiderSummary computes total/24h rides, road distance covered, and earnings at current ₹/km rate.
func (s *Service) GetRiderSummary(ctx context.Context, riderID uuid.UUID) (*riders.RiderEarningsSummaryDTO, *httpapi.APIError) {
	ratePaise := s.GetDeliveryRatePerKMPaise(ctx)
	ratePerKM := httpapi.PaiseToRupees(ratePaise)
	cutoff := s.clk.Now().Add(-24 * time.Hour)

	rows, err := s.pool.Query(ctx, `
		SELECT o.status, o.created_at, o.delivered_at,
		       r.lat, r.lng, o.dropoff_lat, o.dropoff_lng,
		       COALESCE((
		           SELECT d.pickup_distance_m
		           FROM dispatch_offers d
		           WHERE d.order_id = o.id AND d.rider_id = $1 AND d.status = 'ACCEPTED'
		           ORDER BY d.responded_at DESC NULLS LAST
		           LIMIT 1
		       ), 0)
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.rider_id = $1
	`, riderID)
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	defer rows.Close()

	sum := &riders.RiderEarningsSummaryDTO{
		RiderID:   riderID.String(),
		RatePerKM: ratePerKM,
	}
	var totalDistM, dist24hM int64
	for rows.Next() {
		var (
			status      string
			createdAt   time.Time
			deliveredAt *time.Time
			pLat, pLng  float64
			dLat, dLng  float64
			pickupDistM int
		)
		if err := rows.Scan(&status, &createdAt, &deliveredAt, &pLat, &pLng, &dLat, &dLng, &pickupDistM); err != nil {
			return nil, httpapi.ErrInternal()
		}
		sum.TotalRides++
		refTime := createdAt
		if deliveredAt != nil {
			refTime = *deliveredAt
		}
		in24h := !refTime.Before(cutoff)

		switch status {
		case "DELIVERED":
			sum.CompletedRides++
			if in24h {
				sum.Rides24H++
			}
			deliveryDistM := int64(math.Round(geo.RoadDistanceMeters(
				geo.Point{Lat: pLat, Lng: pLng},
				geo.Point{Lat: dLat, Lng: dLng},
			)))
			tripM := int64(pickupDistM) + deliveryDistM
			totalDistM += tripM
			if in24h {
				dist24hM += tripM
			}
		case "CANCELLED":
			sum.CancelledRides++
		default:
			sum.ActiveRides++
		}
	}

	sum.TotalDistanceM = int(totalDistM)
	sum.Distance24HM = int(dist24hM)
	sum.TotalEarnings = httpapi.PaiseToRupees(int64(math.Round((float64(totalDistM) / 1000.0) * float64(ratePaise))))
	sum.Earnings24H = httpapi.PaiseToRupees(int64(math.Round((float64(dist24hM) / 1000.0) * float64(ratePaise))))
	return sum, nil
}

// ListRiderOffers returns active PENDING offers for riderID whose DB deadline has not elapsed,
// enriched with pickup/dropoff coordinates, leg distances, ETAs, and dynamic delivery price.
func (s *Service) ListRiderOffers(ctx context.Context, riderID uuid.UUID) ([]riders.OfferDTO, *httpapi.APIError) {
	ratePaise := s.GetDeliveryRatePerKMPaise(ctx)
	ratePerKM := httpapi.PaiseToRupees(ratePaise)

	rows, err := s.pool.Query(ctx, `
		SELECT d.id, d.order_id, d.status, d.round, d.pickup_distance_m, d.batch_with_order_id, d.surge_level,
		       d.expires_at, d.created_at,
		       u.display_name, r.lat, r.lng, o.dropoff_lat, o.dropoff_lng
		FROM dispatch_offers d
		JOIN orders o ON o.id = d.order_id
		JOIN restaurants r ON r.id = o.restaurant_id
		JOIN users u ON u.id = o.restaurant_id
		WHERE d.rider_id = $1 AND d.status = 'PENDING' AND d.expires_at > now()
		ORDER BY d.created_at DESC
	`, riderID)
	if err != nil {
		return nil, httpapi.ErrInternal()
	}
	defer rows.Close()

	out := make([]riders.OfferDTO, 0)
	for rows.Next() {
		var (
			id, oid    uuid.UUID
			batchID    *uuid.UUID
			surgeLevel *string
			restName   string
			pLat, pLng float64
			dLat, dLng float64
			dto        riders.OfferDTO
		)
		if err := rows.Scan(
			&id, &oid, &dto.Status, &dto.Round, &dto.PickupDistanceM, &batchID, &surgeLevel,
			&dto.ExpiresAt, &dto.CreatedAt,
			&restName, &pLat, &pLng, &dLat, &dLng,
		); err != nil {
			return nil, httpapi.ErrInternal()
		}
		dto.OfferID = id.String()
		dto.OrderID = oid.String()
		dto.RestaurantName = restName
		pickup := geo.Point{Lat: pLat, Lng: pLng}
		dropoff := geo.Point{Lat: dLat, Lng: dLng}
		dto.Pickup = &pickup
		dto.Dropoff = &dropoff

		deliveryDistM := int(math.Round(geo.RoadDistanceMeters(pickup, dropoff)))
		if deliveryDistM < 0 {
			deliveryDistM = 0
		}
		pickupETAS := int(math.Round(float64(dto.PickupDistanceM) / offerSpeedMPS))
		deliveryETAS := int(math.Round(float64(deliveryDistM)/offerSpeedMPS + offerDropoffDwellS))
		totalDistM := dto.PickupDistanceM + deliveryDistM
		totalETAS := pickupETAS + int(offerPickupDwellS) + deliveryETAS
		pricePaise := int64(math.Round((float64(totalDistM) / 1000.0) * float64(ratePaise)))

		dto.PickupETAS = pickupETAS
		dto.DeliveryDistanceM = deliveryDistM
		dto.DeliveryETAS = deliveryETAS
		dto.TotalDistanceM = totalDistM
		dto.TotalETAS = totalETAS
		dto.RatePerKM = ratePerKM
		dto.DeliveryPrice = httpapi.PaiseToRupees(pricePaise)

		if batchID != nil {
			dto.BatchWithOrderID = batchID.String()
		}
		if surgeLevel != nil {
			dto.SurgeLevel = *surgeLevel
		}
		out = append(out, dto)
	}
	return out, nil
}

// OnRiderAvailable wakes up to 3 waiting READY orders around the newly free rider.
// In SURGE mode, orders are prioritized by least slack (promised_delivery_at - now).
func (s *Service) OnRiderAvailable(ctx context.Context, riderID uuid.UUID) error {
	vals, err := s.rdb.HMGet(ctx, rds.KeyRiderLoc(riderID.String()), "lat", "lng").Result()
	if err != nil || len(vals) < 2 || vals[0] == nil || vals[1] == nil {
		return nil
	}
	lat, e1 := strconv.ParseFloat(fmt.Sprint(vals[0]), 64)
	lng, e2 := strconv.ParseFloat(fmt.Sprint(vals[1]), 64)
	if e1 != nil || e2 != nil {
		return nil
	}

	maxRadius := s.cfg.DispatchRadiiKM[len(s.cfg.DispatchRadiiKM)-1]
	waitingIDs, err := s.rdb.GeoSearch(ctx, rds.KeyDispatchWait, &goredis.GeoSearchQuery{
		Longitude:  lng,
		Latitude:   lat,
		Radius:     maxRadius,
		RadiusUnit: "km",
		Sort:       "ASC",
		Count:      20,
	}).Result()
	if err != nil || len(waitingIDs) == 0 {
		return nil
	}

	parsed := make([]uuid.UUID, 0, len(waitingIDs))
	for _, raw := range waitingIDs {
		if id, err := uuid.Parse(raw); err == nil {
			parsed = append(parsed, id)
		}
	}
	if len(parsed) == 0 {
		return nil
	}

	isSurge := s.surge != nil && s.cfg.SurgeEnabled && s.surge.LevelForLocation(ctx, geo.Point{Lat: lat, Lng: lng}) == SurgeHigh
	query := `
		SELECT id, dispatch_round FROM orders
		WHERE id = ANY($1) AND status = 'READY' AND rider_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM dispatch_offers f WHERE f.order_id = orders.id AND f.status = 'PENDING')
		ORDER BY ready_at ASC
		LIMIT 3
	`
	if isSurge {
		// Least-slack priority during surge.
		query = `
			SELECT id, dispatch_round FROM orders
			WHERE id = ANY($1) AND status = 'READY' AND rider_id IS NULL
				AND NOT EXISTS (SELECT 1 FROM dispatch_offers f WHERE f.order_id = orders.id AND f.status = 'PENDING')
			ORDER BY promised_delivery_at ASC
			LIMIT 3
		`
	}

	rows, err := s.pool.Query(ctx, query, parsed)
	if err != nil {
		return err
	}
	type pair struct {
		id    uuid.UUID
		round int
	}
	var wake []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.id, &p.round) == nil {
			wake = append(wake, p)
		}
	}
	rows.Close()

	for _, p := range wake {
		_ = s.enqueuer.Insert(ctx, jobs.DispatchOrderArgs{
			OrderID: p.id,
			Round:   p.round + 1,
		}, nil)
	}
	return nil
}

// SweepExpiredOffers is the 5s backup sweeper for any PENDING offer past expires_at - 2s.
func (s *Service) SweepExpiredOffers(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM dispatch_offers
		WHERE status = 'PENDING' AND expires_at < now() - interval '2 seconds'
		LIMIT 100
	`)
	if err != nil {
		return 0, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()

	count := 0
	for _, id := range ids {
		ok, err := s.ExpireOffer(ctx, id)
		if err == nil && ok {
			count++
		}
	}
	return count, nil
}

// Reconcile runs every 10s to re-dispatch stuck READY orders and rebuild Redis mirror sets.
func (s *Service) Reconcile(ctx context.Context) error {
	// 1. Re-queue any READY, unassigned order with no PENDING offer older than 5s.
	rows, err := s.pool.Query(ctx, `
		SELECT o.id, o.dispatch_round, r.lat, r.lng
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.status = 'READY'
			AND o.rider_id IS NULL
			AND o.ready_at < now() - interval '5 seconds'
			AND NOT EXISTS (SELECT 1 FROM dispatch_offers f WHERE f.order_id = o.id AND f.status = 'PENDING')
		ORDER BY o.promised_delivery_at ASC
		LIMIT 100
	`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var oid uuid.UUID
		var round int
		var lat, lng float64
		if rows.Scan(&oid, &round, &lat, &lng) == nil {
			_ = s.rdb.GeoAdd(ctx, rds.KeyDispatchWait, &goredis.GeoLocation{
				Name:      oid.String(),
				Longitude: lng,
				Latitude:  lat,
			}).Err()
			_ = s.enqueuer.Insert(ctx, jobs.DispatchOrderArgs{
				OrderID: oid,
				Round:   round,
			}, nil)
		}
	}
	rows.Close()

	// 2. Rebuild rider:{id}:orders Redis mirror sets from authoritative Postgres rows.
	activeRows, err := s.pool.Query(ctx, `
		SELECT rider_id, id FROM orders WHERE rider_id IS NOT NULL AND status IN ('READY','PICKED_UP')
	`)
	if err == nil {
		byRider := make(map[string][]any)
		for activeRows.Next() {
			var rid, oid uuid.UUID
			if activeRows.Scan(&rid, &oid) == nil {
				k := rds.KeyRiderOrders(rid.String())
				byRider[k] = append(byRider[k], oid.String())
			}
		}
		activeRows.Close()
		pipe := s.rdb.Pipeline()
		for k, members := range byRider {
			pipe.Del(ctx, k)
			pipe.SAdd(ctx, k, members...)
			pipe.Expire(ctx, k, 24*time.Hour)
		}
		_, _ = pipe.Exec(ctx)
	}
	return nil
}
