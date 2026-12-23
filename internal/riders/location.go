package riders

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/jobs"
	"github.com/tomato-live/tomato/internal/platform/metrics"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
)

const (
	speedEWMAAlpha     = 0.3
	maxPlausibleKmh    = 120.0
	clientTSWindow     = 2 * time.Minute
	minPublishInterval = 2 * time.Second
)

// pingLua atomically updates GEO, last-seen ZSET, latest location hash, and capped trail.
// Stale / out-of-order pings (ts <= prev_ts) are ignored.
// KEYS: rider:geo, rider:seen, rider:{id}:loc, rider:{id}:trail, rider:{id}:orders
// ARGV: id, lng, lat, ts_ms, heading, speed_kmh, ewma_kmh, seen_ms, trail_entry
var pingLua = goredis.NewScript(`
local prev = redis.call('HGET', KEYS[3], 'ts')
if prev and tonumber(prev) >= tonumber(ARGV[4]) then
  return {0, 0, {}}
end
local wasOnline = redis.call('ZSCORE', KEYS[2], ARGV[1])
redis.call('GEOADD', KEYS[1], ARGV[2], ARGV[3], ARGV[1])
redis.call('ZADD',   KEYS[2], ARGV[8], ARGV[1])
redis.call('HSET',   KEYS[3],
  'lat', ARGV[3],
  'lng', ARGV[2],
  'ts', ARGV[4],
  'seen_ms', ARGV[8],
  'heading', ARGV[5],
  'speed_kmh', ARGV[6],
  'ewma_kmh', ARGV[7])
redis.call('LPUSH', KEYS[4], ARGV[9])
redis.call('LTRIM', KEYS[4], 0, 119)
return {1, wasOnline and 0 or 1, redis.call('SMEMBERS', KEYS[5])}
`)

// removeIfStaleLua deletes a rider from rider:seen and rider:geo ONLY if their score
// is still strictly below cutoff_ms, preventing races with simultaneous pings.
// KEYS: rider:seen, rider:geo
// ARGV: id, cutoff_ms
var removeIfStaleLua = goredis.NewScript(`
local score = redis.call('ZSCORE', KEYS[1], ARGV[1])
if not score then return 0 end
if tonumber(score) < tonumber(ARGV[2]) then
  redis.call('ZREM', KEYS[1], ARGV[1])
  redis.call('ZREM', KEYS[2], ARGV[1])
  return 1
end
return 0
`)

// TrackingHook publishes rider location and ETA updates to active order subscribers.
type TrackingHook interface {
	OnRiderLocation(ctx context.Context, riderID uuid.UUID, orderIDs []uuid.UUID, lat, lng, heading, speedKmh float64, at time.Time)
}

// LocationPayload represents a validated rider location ping.
type LocationPayload struct {
	Lat      float64
	Lng      float64
	Heading  float64
	SpeedKmh *float64
	Accuracy *float64
	TS       *time.Time
}

// PingResult is returned by POST /api/riders/:id/location.
type PingResult struct {
	Accepted bool `json:"accepted"`
	Online   bool `json:"online"`
}

// ParseLenientLocation decodes location pings supporting lat/latitude and lng/longitude/lon aliases.
func ParseLenientLocation(raw []byte) (LocationPayload, *httpapi.APIError) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return LocationPayload{}, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Request body is required", nil)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return LocationPayload{}, httpapi.ErrBadRequest(httpapi.CodeMalformedJSON, "Invalid JSON body", nil)
	}

	lat, okLat := readFloat(m, "lat", "latitude")
	lng, okLng := readFloat(m, "lng", "longitude", "lon")
	var issues []httpapi.ValidationIssue
	if !okLat {
		issues = append(issues, httpapi.ValidationIssue{Field: "lat", Issue: "required"})
	}
	if !okLng {
		issues = append(issues, httpapi.ValidationIssue{Field: "lng", Issue: "required"})
	}
	if okLat && okLng && !(geo.Point{Lat: lat, Lng: lng}).Valid() {
		issues = append(issues, httpapi.ValidationIssue{Field: "lat/lng", Issue: "coordinates out of bounds"})
	}
	if len(issues) > 0 {
		return LocationPayload{}, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "Invalid location coordinates", issues)
	}

	var lp LocationPayload
	lp.Lat = lat
	lp.Lng = lng
	if h, ok := readFloat(m, "heading", "bearing"); ok && h >= 0 && h <= 360 {
		lp.Heading = h
	}
	if sp, ok := readFloat(m, "speed", "speed_kmh"); ok && sp >= 0 && sp <= 250 {
		lp.SpeedKmh = &sp
	}
	if acc, ok := readFloat(m, "accuracy"); ok && acc >= 0 {
		lp.Accuracy = &acc
	}
	if rawTS, ok := m["ts"]; ok && rawTS != nil {
		if t, ok := parseTimestamp(rawTS); ok {
			lp.TS = &t
		}
	}
	return lp, nil
}

// LocationService executes the Postgres-free Redis Lua location ingest hot path.
type LocationService struct {
	rdb       *goredis.Client
	enqueuer  jobs.Enqueuer
	clk       clock.Clock
	tracking  TrackingHook
	metrics   *metrics.Metrics
	log       *slog.Logger
	pubMu     sync.Mutex
	lastPubAt map[string]time.Time
}

func NewLocationService(rdb *goredis.Client, enqueuer jobs.Enqueuer, clk clock.Clock, m *metrics.Metrics, log *slog.Logger) *LocationService {
	if clk == nil {
		clk = clock.RealClock{}
	}
	if enqueuer == nil {
		enqueuer = jobs.NoopEnqueuer{}
	}
	return &LocationService{
		rdb:       rdb,
		enqueuer:  enqueuer,
		clk:       clk,
		metrics:   m,
		log:       log,
		lastPubAt: make(map[string]time.Time),
	}
}

func (s *LocationService) SetTrackingHook(h TrackingHook) { s.tracking = h }

// Ingest processes a single rider ping via one Redis Lua EVALSHA call (no Postgres writes).
func (s *LocationService) Ingest(ctx context.Context, riderID uuid.UUID, lp LocationPayload) (PingResult, error) {
	start := time.Now()
	now := s.clk.Now()
	seenMs := now.UnixMilli()

	// Ordering uses client ts when sane (±2 min), otherwise server receive time.
	orderTS := now
	if lp.TS != nil {
		diff := lp.TS.Sub(now)
		if diff >= -clientTSWindow && diff <= clientTSWindow {
			orderTS = lp.TS.UTC()
		}
	}
	tsMs := orderTS.UnixMilli()

	ridStr := riderID.String()
	locKey := rds.KeyRiderLoc(ridStr)

	// Read previous sample for EWMA speed smoothing & GPS glitch rejection.
	speedKmh := 0.0
	ewmaKmh := 0.0
	heading := lp.Heading
	prevVals, err := s.rdb.HMGet(ctx, locKey, "lat", "lng", "ts", "ewma_kmh").Result()
	if err == nil && len(prevVals) == 4 && prevVals[0] != nil && prevVals[1] != nil && prevVals[2] != nil {
		prevLat, err1 := strconv.ParseFloat(fmt.Sprint(prevVals[0]), 64)
		prevLng, err2 := strconv.ParseFloat(fmt.Sprint(prevVals[1]), 64)
		prevTSMs, err3 := strconv.ParseInt(fmt.Sprint(prevVals[2]), 10, 64)
		prevEWMA, _ := strconv.ParseFloat(fmt.Sprint(prevVals[3]), 64)
		ewmaKmh = prevEWMA

		if err1 == nil && err2 == nil && err3 == nil && tsMs > prevTSMs {
			dtHours := float64(tsMs-prevTSMs) / 3600000.0
			prevPt := geo.Point{Lat: prevLat, Lng: prevLng}
			curPt := geo.Point{Lat: lp.Lat, Lng: lp.Lng}
			distM := geo.HaversineMeters(prevPt, curPt)
			if dtHours > 0 {
				impliedKmh := (distM / 1000.0) / dtHours
				// Ignore GPS jumps > 120 km/h for speed estimation (still update position).
				if impliedKmh <= maxPlausibleKmh {
					speedKmh = impliedKmh
					if lp.SpeedKmh != nil && *lp.SpeedKmh <= maxPlausibleKmh {
						speedKmh = *lp.SpeedKmh
					}
					if prevEWMA <= 0 {
						ewmaKmh = speedKmh
					} else {
						ewmaKmh = speedEWMAAlpha*speedKmh + (1-speedEWMAAlpha)*prevEWMA
					}
				}
			}
			if heading == 0 && distM >= 5 {
				heading = geo.BearingDegrees(prevPt, curPt)
			}
		}
	} else if lp.SpeedKmh != nil && *lp.SpeedKmh <= maxPlausibleKmh {
		speedKmh = *lp.SpeedKmh
		ewmaKmh = speedKmh
	}

	trailEntry := fmt.Sprintf("%.6f,%.6f,%d", lp.Lat, lp.Lng, tsMs)
	keys := []string{
		rds.KeyRiderGeo,
		rds.KeyRiderSeen,
		locKey,
		rds.KeyRiderTrail(ridStr),
		rds.KeyRiderOrders(ridStr),
	}

	res, err := pingLua.Run(ctx, s.rdb, keys,
		ridStr,
		strconv.FormatFloat(lp.Lng, 'f', 7, 64),
		strconv.FormatFloat(lp.Lat, 'f', 7, 64),
		tsMs,
		strconv.FormatFloat(heading, 'f', 1, 64),
		strconv.FormatFloat(speedKmh, 'f', 2, 64),
		strconv.FormatFloat(ewmaKmh, 'f', 2, 64),
		seenMs,
		trailEntry,
	).Slice()
	if s.metrics != nil {
		s.metrics.PingIngestDuration.Observe(time.Since(start).Seconds())
	}
	if err != nil {
		if s.metrics != nil {
			s.metrics.PingsTotal.WithLabelValues("error").Inc()
		}
		return PingResult{}, fmt.Errorf("execute ping lua: %w", err)
	}

	accepted := toInt64(res[0]) == 1
	cameOnline := toInt64(res[1]) == 1

	if !accepted {
		if s.metrics != nil {
			s.metrics.PingsTotal.WithLabelValues("stale").Inc()
		}
		return PingResult{Accepted: false, Online: true}, nil
	}
	if s.metrics != nil {
		s.metrics.PingsTotal.WithLabelValues("accepted").Inc()
	}

	// Rider transitioned OFFLINE -> ONLINE: persist presence and trigger waiting-order dispatch asynchronously.
	if cameOnline {
		_ = s.enqueuer.Insert(ctx, jobs.RiderPresenceChangedArgs{
			RiderID:   riderID,
			Presence:  "ONLINE",
			ChangedAt: now,
		}, nil)
		_ = s.enqueuer.Insert(ctx, jobs.RiderAvailableArgs{
			RiderID: riderID,
		}, nil)
	}

	// Publish tracking updates only for active orders, throttled to at most once every 2s per order.
	if s.tracking != nil && len(res) >= 3 {
		if rawOrders, ok := res[2].([]any); ok && len(rawOrders) > 0 {
			toPublish := make([]uuid.UUID, 0, len(rawOrders))
			for _, elem := range rawOrders {
				oidStr := fmt.Sprint(elem)
				if oid, err := uuid.Parse(oidStr); err == nil {
					if s.shouldPublish(oidStr, now) {
						toPublish = append(toPublish, oid)
					}
				}
			}
			if len(toPublish) > 0 {
				effSpeed := ewmaKmh
				if effSpeed <= 0 {
					effSpeed = speedKmh
				}
				s.tracking.OnRiderLocation(ctx, riderID, toPublish, lp.Lat, lp.Lng, heading, effSpeed, now)
			}
		}
	}

	return PingResult{Accepted: true, Online: true}, nil
}

// GetRiderLocation reads a rider's latest cached position and speed from Redis.
func (s *LocationService) GetRiderLocation(ctx context.Context, riderID uuid.UUID) (lat, lng float64, lastSeenAt *time.Time, ok bool) {
	vals, err := s.rdb.HMGet(ctx, rds.KeyRiderLoc(riderID.String()), "lat", "lng", "seen_ms", "ts").Result()
	if err != nil || len(vals) < 4 || vals[0] == nil || vals[1] == nil {
		return 0, 0, nil, false
	}
	lat, err1 := strconv.ParseFloat(fmt.Sprint(vals[0]), 64)
	lng, err2 := strconv.ParseFloat(fmt.Sprint(vals[1]), 64)
	if err1 != nil || err2 != nil {
		return 0, 0, nil, false
	}
	msRaw := vals[2]
	if msRaw == nil {
		msRaw = vals[3]
	}
	if msRaw != nil {
		if ms, err := strconv.ParseInt(fmt.Sprint(msRaw), 10, 64); err == nil {
			t := time.UnixMilli(ms).UTC()
			lastSeenAt = &t
		}
	}
	return lat, lng, lastSeenAt, true
}

// GetRiderSpeedKmh returns the smoothed EWMA speed if known and positive.
func (s *LocationService) GetRiderSpeedKmh(ctx context.Context, riderID uuid.UUID) (float64, bool) {
	v, err := s.rdb.HGet(ctx, rds.KeyRiderLoc(riderID.String()), "ewma_kmh").Result()
	if err != nil {
		return 0, false
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return 0, false
	}
	return f, true
}

// IsRiderStationary checks whether a rider's trail over the last window shows < minMoveM movement.
func (s *LocationService) IsRiderStationary(ctx context.Context, riderID uuid.UUID, window time.Duration, minMoveM float64) bool {
	entries, err := s.rdb.LRange(ctx, rds.KeyRiderTrail(riderID.String()), 0, 119).Result()
	if err != nil || len(entries) < 2 {
		return false
	}
	cutoff := s.clk.Now().Add(-window).UnixMilli()
	var points []geo.Point
	for _, e := range entries {
		parts := strings.Split(e, ",")
		if len(parts) != 3 {
			continue
		}
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || ts < cutoff {
			break
		}
		lat, e1 := strconv.ParseFloat(parts[0], 64)
		lng, e2 := strconv.ParseFloat(parts[1], 64)
		if e1 == nil && e2 == nil {
			points = append(points, geo.Point{Lat: lat, Lng: lng})
		}
	}
	if len(points) < 2 {
		return false
	}
	maxDist := 0.0
	origin := points[0]
	for _, p := range points[1:] {
		if d := geo.HaversineMeters(origin, p); d > maxDist {
			maxDist = d
		}
	}
	return maxDist < minMoveM
}

func (s *LocationService) shouldPublish(orderID string, now time.Time) bool {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	if last, ok := s.lastPubAt[orderID]; ok && now.Sub(last) < minPublishInterval {
		return false
	}
	s.lastPubAt[orderID] = now
	if len(s.lastPubAt) > 10000 {
		cutoff := now.Add(-5 * time.Minute)
		for k, v := range s.lastPubAt {
			if v.Before(cutoff) {
				delete(s.lastPubAt, k)
			}
		}
	}
	return true
}

func readFloat(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch n := v.(type) {
			case json.Number:
				f, err := n.Float64()
				if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					return f, true
				}
			case float64:
				if !math.IsNaN(n) && !math.IsInf(n, 0) {
					return n, true
				}
			case int:
				return float64(n), true
			case string:
				f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
				if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					return f, true
				}
			}
		}
	}
	return 0, false
}

func parseTimestamp(v any) (time.Time, bool) {
	switch t := v.(type) {
	case json.Number:
		i, err := t.Int64()
		if err != nil {
			f, fErr := t.Float64()
			if fErr != nil {
				return time.Time{}, false
			}
			i = int64(f)
		}
		if i > 1e12 {
			return time.UnixMilli(i).UTC(), true
		}
		return time.Unix(i, 0).UTC(), true
	case string:
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(t)); err == nil {
			return parsed.UTC(), true
		}
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(t)); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return 0
	}
}
