package riders

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/jobs"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
)

// OfflineOfferHandler is implemented by dispatch to immediately expire pending offers
// and release unpicked assigned orders when a rider goes offline.
type OfflineOfferHandler interface {
	ExpireRiderPendingOffers(ctx context.Context, riderID uuid.UUID, reason string) error
	ReleaseOrderForOfflineRider(ctx context.Context, orderID, riderID uuid.UUID) error
}

// PresenceSweeper detects riders silent past RiderOfflineAfter and acts immediately (§11).
type PresenceSweeper struct {
	cfg     config.Config
	pool    *pgxpool.Pool
	rdb     *goredis.Client
	clk     clock.Clock
	offers  OfflineOfferHandler
	log     *slog.Logger
}

func NewPresenceSweeper(cfg config.Config, pool *pgxpool.Pool, rdb *goredis.Client, clk clock.Clock, log *slog.Logger) *PresenceSweeper {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &PresenceSweeper{
		cfg:  cfg,
		pool: pool,
		rdb:  rdb,
		clk:  clk,
		log:  log,
	}
}

func (ps *PresenceSweeper) SetOfflineOfferHandler(h OfflineOfferHandler) { ps.offers = h }

// SweepOnce identifies stale riders, removes them atomically from Redis if still stale,
// marks them OFFLINE in Postgres, cancels their pending offers, and releases stale pickups.
func (ps *PresenceSweeper) SweepOnce(ctx context.Context) (int, error) {
	now := ps.clk.Now()
	cutoffMs := now.Add(-ps.cfg.RiderOfflineAfter).UnixMilli()

	staleIDs, err := ps.rdb.ZRangeByScore(ctx, rds.KeyRiderSeen, &goredis.ZRangeBy{
		Min: "-inf",
		Max: strconv.FormatInt(cutoffMs-1, 10),
	}).Result()
	if err != nil {
		return 0, fmt.Errorf("zrangebyscore rider:seen: %w", err)
	}

	evicted := make([]uuid.UUID, 0, len(staleIDs))
	for _, rawID := range staleIDs {
		removed, err := removeIfStaleLua.Run(ctx, ps.rdb,
			[]string{rds.KeyRiderSeen, rds.KeyRiderGeo},
			rawID, cutoffMs,
		).Int64()
		if err != nil || removed == 0 {
			continue
		}
		if uid, err := uuid.Parse(rawID); err == nil {
			evicted = append(evicted, uid)
		}
	}

	if len(evicted) > 0 {
		// One batched Postgres update for presence.
		if _, err := ps.pool.Exec(ctx, `
			UPDATE riders
			SET presence = 'OFFLINE', presence_changed_at = now()
			WHERE id = ANY($1)
		`, evicted); err != nil {
			return len(evicted), fmt.Errorf("batch update offline riders: %w", err)
		}

		for _, rid := range evicted {
			if ps.log != nil {
				ps.log.Info("rider marked offline", "rider_id", rid.String())
			}
			if ps.offers != nil {
				if err := ps.offers.ExpireRiderPendingOffers(ctx, rid, "RIDER_OFFLINE"); err != nil && ps.log != nil {
					ps.log.Warn("failed to expire pending offers for offline rider", "rider_id", rid.String(), "error", err.Error())
				}
			}
		}
	}

	// Step 5: Release READY (not yet picked up) orders assigned to riders offline > RiderReleaseAfter.
	if ps.offers != nil {
		releaseCutoff := now.Add(-ps.cfg.RiderReleaseAfter)
		rows, err := ps.pool.Query(ctx, `
			SELECT o.id, o.rider_id
			FROM orders o
			JOIN riders r ON r.id = o.rider_id
			WHERE o.status = 'READY'
				AND o.rider_id IS NOT NULL
				AND r.presence = 'OFFLINE'
				AND r.presence_changed_at < $1
		`, releaseCutoff)
		if err == nil {
			type pair struct {
				orderID uuid.UUID
				riderID uuid.UUID
			}
			var toRelease []pair
			for rows.Next() {
				var p pair
				if rows.Scan(&p.orderID, &p.riderID) == nil {
					toRelease = append(toRelease, p)
				}
			}
			rows.Close()
			for _, p := range toRelease {
				if err := ps.offers.ReleaseOrderForOfflineRider(ctx, p.orderID, p.riderID); err != nil && ps.log != nil {
					ps.log.Warn("failed to release order for offline rider", "order_id", p.orderID.String(), "rider_id", p.riderID.String(), "error", err.Error())
				}
			}
		}
	}

	// Step 6: Flag already PICKED_UP orders whose rider is offline (idempotent event check).
	_, _ = ps.pool.Exec(ctx, `
		INSERT INTO order_events (order_id, kind, actor_role, data)
		SELECT o.id, 'RIDER_OFFLINE', 'system', jsonb_build_object('rider_id', o.rider_id::text)
		FROM orders o
		JOIN riders r ON r.id = o.rider_id
		WHERE o.status = 'PICKED_UP'
			AND r.presence = 'OFFLINE'
			AND NOT EXISTS (
				SELECT 1 FROM order_events e
				WHERE e.order_id = o.id AND e.kind = 'RIDER_OFFLINE'
					AND e.created_at > COALESCE(r.presence_changed_at, now() - interval '1 hour')
			)
	`)

	return len(evicted), nil
}

// PresenceChangedWorker writes ONLINE/OFFLINE transitions to Postgres asynchronously.
type PresenceChangedWorker struct {
	river.WorkerDefaults[jobs.RiderPresenceChangedArgs]
	pool *pgxpool.Pool
}

func NewPresenceChangedWorker(pool *pgxpool.Pool) *PresenceChangedWorker {
	return &PresenceChangedWorker{pool: pool}
}

func (w *PresenceChangedWorker) Work(ctx context.Context, job *river.Job[jobs.RiderPresenceChangedArgs]) error {
	_, err := w.pool.Exec(ctx, `
		UPDATE riders
		SET presence = $2, presence_changed_at = $3
		WHERE id = $1 AND (presence_changed_at IS NULL OR presence_changed_at <= $3)
	`, job.Args.RiderID, job.Args.Presence, job.Args.ChangedAt)
	return err
}

// PresenceSweepWorker runs every 5 seconds on the elected River leader.
type PresenceSweepWorker struct {
	river.WorkerDefaults[jobs.PresenceSweepArgs]
	sweeper *PresenceSweeper
}

func NewPresenceSweepWorker(sweeper *PresenceSweeper) *PresenceSweepWorker {
	return &PresenceSweepWorker{sweeper: sweeper}
}

func (w *PresenceSweepWorker) Work(ctx context.Context, _ *river.Job[jobs.PresenceSweepArgs]) error {
	_, err := w.sweeper.SweepOnce(ctx)
	return err
}

// IsOnline checks whether a rider's last-seen score in Redis is within the offline threshold.
func IsOnline(ctx context.Context, rdb *goredis.Client, riderID uuid.UUID, now time.Time, offlineAfter time.Duration) bool {
	score, err := rdb.ZScore(ctx, rds.KeyRiderSeen, riderID.String()).Result()
	if err != nil {
		return false
	}
	return int64(score) >= now.Add(-offlineAfter).UnixMilli()
}
