package dispatch

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/jobs"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
)

const (
	SurgeNormal = "NORMAL"
	SurgeBusy   = "BUSY"
	SurgeHigh   = "SURGE"
)

// SurgeCell represents supply/demand pressure in a geohash-5 zone (~5×5 km).
type SurgeCell struct {
	Geohash5   string  `json:"geohash5"`
	Demand     int     `json:"demand"`
	Supply     int     `json:"supply"`
	Pressure   float64 `json:"pressure"`
	Level      string  `json:"level"`
	Multiplier float64 `json:"multiplier"`
	UpdatedAt  string  `json:"updated_at"`
}

// SurgeService calculates and reads per-cell surge levels stored in Redis.
type SurgeService struct {
	cfg  config.Config
	pool *pgxpool.Pool
	rdb  *goredis.Client
	clk  clock.Clock
}

func NewSurgeService(cfg config.Config, pool *pgxpool.Pool, rdb *goredis.Client, clk clock.Clock) *SurgeService {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &SurgeService{cfg: cfg, pool: pool, rdb: rdb, clk: clk}
}

// ClassifyPressure maps demand/supply pressure to NORMAL, BUSY, or SURGE (§15.3).
func ClassifyPressure(demand, supply int) (pressure float64, level string, mult float64) {
	denom := supply
	if denom < 1 {
		denom = 1
	}
	pressure = float64(demand) / float64(denom)
	switch {
	case pressure > 1.5:
		return pressure, SurgeHigh, 1.50
	case pressure >= 0.8:
		return pressure, SurgeBusy, 1.20
	default:
		return pressure, SurgeNormal, 1.00
	}
}

// ComputeAll recomputes demand/supply per geohash-5 cell and caches each hash with a 30s TTL.
func (s *SurgeService) ComputeAll(ctx context.Context) ([]SurgeCell, error) {
	if !s.cfg.SurgeEnabled {
		return nil, nil
	}
	demandByCell := make(map[string]int)
	supplyByCell := make(map[string]int)

	// Demand = READY unassigned orders + ACCEPTED orders due to be ready within 5 min.
	rows, err := s.pool.Query(ctx, `
		SELECT r.lat, r.lng
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE (o.status = 'READY' AND o.rider_id IS NULL)
			OR (o.status = 'ACCEPTED' AND COALESCE(o.accepted_at, o.created_at) + make_interval(secs => o.prep_estimate_s) <= now() + interval '5 minutes')
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var lat, lng float64
		if rows.Scan(&lat, &lng) == nil {
			cell := geo.Geohash(lat, lng, 5)
			demandByCell[cell]++
		}
	}
	rows.Close()

	// Supply = online riders with spare capacity and no pending offer.
	now := s.clk.Now()
	cutoffMs := strconv.FormatInt(now.Add(-s.cfg.RiderOfflineAfter).UnixMilli(), 10)
	onlineIDs, err := s.rdb.ZRangeByScore(ctx, rds.KeyRiderSeen, &goredis.ZRangeBy{
		Min: cutoffMs,
		Max: "+inf",
	}).Result()
	if err == nil && len(onlineIDs) > 0 {
		freeRows, err := s.pool.Query(ctx, `
			SELECT r.id::text
			FROM riders r
			WHERE r.id::text = ANY($1)
				AND r.active_load < r.capacity
				AND NOT EXISTS (SELECT 1 FROM dispatch_offers f WHERE f.rider_id = r.id AND f.status = 'PENDING')
		`, onlineIDs)
		if err == nil {
			for freeRows.Next() {
				var rid string
				if freeRows.Scan(&rid) == nil {
					vals, err := s.rdb.HMGet(ctx, rds.KeyRiderLoc(rid), "lat", "lng").Result()
					if err == nil && len(vals) == 2 && vals[0] != nil && vals[1] != nil {
						lat, e1 := strconv.ParseFloat(fmt.Sprint(vals[0]), 64)
						lng, e2 := strconv.ParseFloat(fmt.Sprint(vals[1]), 64)
						if e1 == nil && e2 == nil {
							supplyByCell[geo.Geohash(lat, lng, 5)]++
						}
					}
				}
			}
			freeRows.Close()
		}
	}

	// Merge all seen cells.
	allCells := make(map[string]struct{}, len(demandByCell)+len(supplyByCell))
	for k := range demandByCell {
		allCells[k] = struct{}{}
	}
	for k := range supplyByCell {
		allCells[k] = struct{}{}
	}

	updatedAt := now.UTC().Format(time.RFC3339)
	out := make([]SurgeCell, 0, len(allCells))
	pipe := s.rdb.Pipeline()
	for cell := range allCells {
		d := demandByCell[cell]
		sup := supplyByCell[cell]
		pressure, level, mult := ClassifyPressure(d, sup)
		sc := SurgeCell{
			Geohash5:   cell,
			Demand:     d,
			Supply:     sup,
			Pressure:   pressure,
			Level:      level,
			Multiplier: mult,
			UpdatedAt:  updatedAt,
		}
		out = append(out, sc)
		key := rds.KeySurgeCell(cell)
		pipe.HSet(ctx, key,
			"demand", d,
			"supply", sup,
			"pressure", pressure,
			"level", level,
			"multiplier", mult,
			"updated_at", updatedAt,
		)
		pipe.Expire(ctx, key, rds.DefaultSurgeTTL)
	}
	if len(out) > 0 {
		_, _ = pipe.Exec(ctx)
	}
	return out, nil
}

// LevelForLocation returns NORMAL, BUSY, or SURGE for a coordinate.
func (s *SurgeService) LevelForLocation(ctx context.Context, pt geo.Point) string {
	if !s.cfg.SurgeEnabled || s.rdb == nil {
		return SurgeNormal
	}
	cell := geo.Geohash(pt.Lat, pt.Lng, 5)
	level, err := s.rdb.HGet(ctx, rds.KeySurgeCell(cell), "level").Result()
	if err != nil || level == "" {
		return SurgeNormal
	}
	return level
}

// MultiplierForLocation implements orders.SurgeLookup.
func (s *SurgeService) MultiplierForLocation(ctx context.Context, pt geo.Point) float64 {
	if !s.cfg.SurgeEnabled || s.rdb == nil {
		return 1.0
	}
	cell := geo.Geohash(pt.Lat, pt.Lng, 5)
	v, err := s.rdb.HGet(ctx, rds.KeySurgeCell(cell), "multiplier").Result()
	if err != nil {
		return 1.0
	}
	m, err := strconv.ParseFloat(v, 64)
	if err != nil || m < 1.0 {
		return 1.0
	}
	return m
}

// ListCells reads all active surge hashes currently cached in Redis.
func (s *SurgeService) ListCells(ctx context.Context) ([]SurgeCell, error) {
	if s.rdb == nil {
		return []SurgeCell{}, nil
	}
	var cursor uint64
	out := make([]SurgeCell, 0)
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, "surge:*", 100).Result()
		if err != nil {
			return out, err
		}
		for _, k := range keys {
			m, err := s.rdb.HGetAll(ctx, k).Result()
			if err != nil || len(m) == 0 {
				continue
			}
			d, _ := strconv.Atoi(m["demand"])
			sup, _ := strconv.Atoi(m["supply"])
			p, _ := strconv.ParseFloat(m["pressure"], 64)
			mult, _ := strconv.ParseFloat(m["multiplier"], 64)
			if mult < 1 {
				mult = 1
			}
			out = append(out, SurgeCell{
				Geohash5:   k[len("surge:"):],
				Demand:     d,
				Supply:     sup,
				Pressure:   p,
				Level:      m["level"],
				Multiplier: mult,
				UpdatedAt:  m["updated_at"],
			})
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return out, nil
}

// SurgeComputeWorker runs every 10 s on the elected River leader.
type SurgeComputeWorker struct {
	river.WorkerDefaults[jobs.SurgeComputeArgs]
	surge *SurgeService
}

func NewSurgeComputeWorker(surge *SurgeService) *SurgeComputeWorker {
	return &SurgeComputeWorker{surge: surge}
}

func (w *SurgeComputeWorker) Work(ctx context.Context, _ *river.Job[jobs.SurgeComputeArgs]) error {
	_, err := w.surge.ComputeAll(ctx)
	return err
}
