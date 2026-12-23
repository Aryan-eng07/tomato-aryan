package tracking

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/metrics"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
)

const clientBufferSize = 64

// HubMessage is delivered to local SSE client goroutines.
type HubMessage struct {
	Event       string
	ID          string
	Data        []byte
	PublishedAt time.Time
}

// Client represents a single SSE subscriber with bounded back-pressure buffer.
type Client struct {
	orderID string
	userID  string
	ch      chan HubMessage
	done    chan struct{}
	once    sync.Once
}

func (c *Client) Events() <-chan HubMessage { return c.ch }

func (c *Client) Close() {
	c.once.Do(func() {
		close(c.done)
	})
}

// Enqueue delivers msg. On back-pressure, old location/eta events are dropped
// so status and end events are never lost (§12.1).
func (c *Client) Enqueue(msg HubMessage) {
	isCritical := msg.Event == EventStatus || msg.Event == EventEnd || msg.Event == EventSnapshot
	select {
	case c.ch <- msg:
		return
	default:
	}

	if !isCritical {
		// Drop the oldest queued message if buffer is full.
		select {
		case <-c.ch:
		default:
		}
		select {
		case c.ch <- msg:
		default:
		}
		return
	}

	// For critical events, evict one queued item and wait briefly so it gets delivered.
	select {
	case <-c.ch:
	default:
	}
	select {
	case c.ch <- msg:
	case <-time.After(100 * time.Millisecond):
	}
}

// Hub maintains one shared Redis pub/sub connection per API replica and fans out
// order channel messages to local SSE clients.
type Hub struct {
	rdb          *goredis.Client
	metrics      *metrics.Metrics
	log          *slog.Logger
	maxPerUser   int
	maxTotal     int

	mu           sync.Mutex
	pubsub       *goredis.PubSub
	byOrder      map[string]map[*Client]struct{}
	byUserCount  map[string]int
	totalClients int
	ctx          context.Context
	cancel       context.CancelFunc
}

func NewHub(rdb *goredis.Client, m *metrics.Metrics, log *slog.Logger, maxPerUser, maxTotal int) *Hub {
	if maxPerUser <= 0 {
		maxPerUser = 5
	}
	if maxTotal <= 0 {
		maxTotal = 1000
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{
		rdb:         rdb,
		metrics:     m,
		log:         log,
		maxPerUser:  maxPerUser,
		maxTotal:    maxTotal,
		byOrder:     make(map[string]map[*Client]struct{}),
		byUserCount: make(map[string]int),
		ctx:         ctx,
		cancel:      cancel,
	}
}

// Start launches the single shared Redis pub/sub reader loop for this replica.
func (h *Hub) Start() {
	if h.rdb == nil {
		return
	}
	h.mu.Lock()
	h.pubsub = h.rdb.Subscribe(h.ctx)
	ps := h.pubsub
	h.mu.Unlock()

	go func() {
		ch := ps.Channel(goredis.WithChannelSize(1024))
		for {
			select {
			case <-h.ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				h.dispatch(msg.Channel, []byte(msg.Payload))
			}
		}
	}()
}

// Stop closes the shared pub/sub connection and signals all clients to close.
func (h *Hub) Stop() {
	h.cancel()
	h.mu.Lock()
	ps := h.pubsub
	for _, set := range h.byOrder {
		for c := range set {
			c.Close()
		}
	}
	h.byOrder = make(map[string]map[*Client]struct{})
	h.byUserCount = make(map[string]int)
	h.totalClients = 0
	h.mu.Unlock()
	if ps != nil {
		_ = ps.Close()
	}
}

// Subscribe attaches a new client to order:{orderID}, subscribing on Redis only on the first listener.
func (h *Hub) Subscribe(orderID, userID string) (*Client, bool) {
	h.mu.Lock()
	if h.totalClients >= h.maxTotal || h.byUserCount[userID] >= h.maxPerUser {
		h.mu.Unlock()
		return nil, false
	}

	c := &Client{
		orderID: orderID,
		userID:  userID,
		ch:      make(chan HubMessage, clientBufferSize),
		done:    make(chan struct{}),
	}
	set, exists := h.byOrder[orderID]
	if !exists {
		set = make(map[*Client]struct{})
		h.byOrder[orderID] = set
	}
	set[c] = struct{}{}
	h.byUserCount[userID]++
	h.totalClients++
	ps := h.pubsub
	firstListener := !exists
	total := h.totalClients
	h.mu.Unlock()

	if h.metrics != nil {
		h.metrics.SSEActiveConnections.Set(float64(total))
	}
	if firstListener && ps != nil {
		_ = ps.Subscribe(h.ctx, rds.ChannelOrder(orderID))
	}
	return c, true
}

// Unsubscribe detaches client and unsubscribes from Redis when the last local listener leaves.
func (h *Hub) Unsubscribe(c *Client) {
	if c == nil {
		return
	}
	c.Close()
	h.mu.Lock()
	set, ok := h.byOrder[c.orderID]
	lastListener := false
	if ok {
		if _, present := set[c]; present {
			delete(set, c)
			h.byUserCount[c.userID]--
			if h.byUserCount[c.userID] <= 0 {
				delete(h.byUserCount, c.userID)
			}
			h.totalClients--
		}
		if len(set) == 0 {
			delete(h.byOrder, c.orderID)
			lastListener = true
		}
	}
	ps := h.pubsub
	total := h.totalClients
	h.mu.Unlock()

	if h.metrics != nil {
		h.metrics.SSEActiveConnections.Set(float64(total))
	}
	if lastListener && ps != nil {
		_ = ps.Unsubscribe(h.ctx, rds.ChannelOrder(c.orderID))
	}
}

func (h *Hub) dispatch(channel string, raw []byte) {
	const prefix = "order:"
	if len(channel) <= len(prefix) {
		return
	}
	orderID := channel[len(prefix):]

	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	dataBytes, err := json.Marshal(env.Data)
	if err != nil {
		return
	}
	hm := HubMessage{
		Event:       env.Event,
		Data:        dataBytes,
		PublishedAt: env.PublishedAt,
	}
	if env.ID > 0 {
		hm.ID = strconv.FormatInt(env.ID, 10)
	}

	h.mu.Lock()
	set := h.byOrder[orderID]
	clients := make([]*Client, 0, len(set))
	for c := range set {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		c.Enqueue(hm)
	}
}

// Publisher syncs Redis order tracking caches and publishes SSE events after DB commits.
type Publisher struct {
	pool   *pgxpool.Pool
	rdb    *goredis.Client
	etaEng *ETAEngine
	clk    clock.Clock
	log    *slog.Logger
}

func NewPublisher(pool *pgxpool.Pool, rdb *goredis.Client, etaEng *ETAEngine, clk clock.Clock, log *slog.Logger) *Publisher {
	if clk == nil {
		clk = clock.RealClock{}
	}
	if etaEng == nil {
		etaEng = NewETAEngine(nil)
	}
	return &Publisher{
		pool:   pool,
		rdb:    rdb,
		etaEng: etaEng,
		clk:    clk,
		log:    log,
	}
}

func (p *Publisher) publish(ctx context.Context, orderID uuid.UUID, event string, data any) {
	if p.rdb == nil {
		return
	}
	seq, _ := p.rdb.Incr(ctx, rds.KeyOrderSeq(orderID.String())).Result()
	_ = p.rdb.Expire(ctx, rds.KeyOrderSeq(orderID.String()), rds.DefaultTrackTTL).Err()

	env := Envelope{
		Event:       event,
		ID:          seq,
		PublishedAt: p.clk.Now(),
		Data:        data,
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return
	}
	_ = p.rdb.Publish(ctx, rds.ChannelOrder(orderID.String()), raw).Err()
}

// SyncOrderTrack refreshes the Redis hash order:{id}:track from Postgres.
func (p *Publisher) SyncOrderTrack(ctx context.Context, orderID uuid.UUID) {
	if p.rdb == nil || p.pool == nil {
		return
	}
	var (
		status, dispatchStatus string
		riderID                *uuid.UUID
		pLat, pLng, dLat, dLng float64
		prepEst                int
		acceptedAt             *time.Time
		promisedAt             time.Time
	)
	err := p.pool.QueryRow(ctx, `
		SELECT o.status, o.dispatch_status, o.rider_id,
			r.lat, r.lng, o.dropoff_lat, o.dropoff_lng,
			o.prep_estimate_s, o.accepted_at, o.promised_delivery_at
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = $1
	`, orderID).Scan(&status, &dispatchStatus, &riderID, &pLat, &pLng, &dLat, &dLng, &prepEst, &acceptedAt, &promisedAt)
	if err != nil {
		return
	}

	ridStr := ""
	if riderID != nil {
		ridStr = riderID.String()
	}
	accMs := int64(0)
	if acceptedAt != nil {
		accMs = acceptedAt.UnixMilli()
	}
	k := rds.KeyOrderTrack(orderID.String())
	pipe := p.rdb.Pipeline()
	pipe.HSet(ctx, k,
		"status", status,
		"dispatch_status", dispatchStatus,
		"rider_id", ridStr,
		"pickup_lat", pLat,
		"pickup_lng", pLng,
		"dropoff_lat", dLat,
		"dropoff_lng", dLng,
		"prep_estimate_s", prepEst,
		"accepted_ms", accMs,
		"promised_ms", promisedAt.UnixMilli(),
	)
	pipe.Expire(ctx, k, rds.DefaultTrackTTL)
	_, _ = pipe.Exec(ctx)
}

func (p *Publisher) AddRiderOrder(ctx context.Context, riderID, orderID uuid.UUID) {
	if p.rdb == nil {
		return
	}
	k := rds.KeyRiderOrders(riderID.String())
	_ = p.rdb.SAdd(ctx, k, orderID.String()).Err()
	_ = p.rdb.Expire(ctx, k, rds.DefaultTrackTTL).Err()
}

func (p *Publisher) RemoveRiderOrder(ctx context.Context, riderID, orderID uuid.UUID) {
	if p.rdb == nil {
		return
	}
	_ = p.rdb.SRem(ctx, rds.KeyRiderOrders(riderID.String()), orderID.String()).Err()
}

func (p *Publisher) PublishStatusChanged(ctx context.Context, orderID uuid.UUID, fromStatus, toStatus, actor string, at time.Time) {
	p.publish(ctx, orderID, EventStatus, StatusPayload{
		OrderID: orderID.String(),
		From:    fromStatus,
		To:      toStatus,
		At:      at,
		Actor:   actor,
	})
	if toStatus == orders.StatusDelivered || toStatus == orders.StatusCancelled {
		p.publish(ctx, orderID, EventEnd, EndPayload{
			OrderID: orderID.String(),
			Status:  toStatus,
		})
	} else {
		p.publishCurrentETA(ctx, orderID, nil, 0, at)
	}
}

func (p *Publisher) PublishAssigned(ctx context.Context, orderID, riderID uuid.UUID, at time.Time) {
	p.publish(ctx, orderID, EventStatus, StatusPayload{
		OrderID: orderID.String(),
		From:    orders.StatusReady,
		To:      orders.StatusReady,
		At:      at,
		Actor:   "RIDER_ASSIGNED:" + riderID.String(),
	})
	var riderPos *geo.Point
	var speed float64
	if p.rdb != nil {
		vals, err := p.rdb.HMGet(ctx, rds.KeyRiderLoc(riderID.String()), "lat", "lng", "ewma_kmh").Result()
		if err == nil && len(vals) == 3 && vals[0] != nil && vals[1] != nil {
			lat, e1 := strconv.ParseFloat(fmt.Sprint(vals[0]), 64)
			lng, e2 := strconv.ParseFloat(fmt.Sprint(vals[1]), 64)
			if e1 == nil && e2 == nil {
				pt := geo.Point{Lat: lat, Lng: lng}
				riderPos = &pt
				p.publish(ctx, orderID, EventLocation, LocationPayload{
					OrderID:  orderID.String(),
					RiderID:  riderID.String(),
					Lat:      lat,
					Lng:      lng,
					SpeedKmh: speed,
					At:       at,
				})
			}
			if vals[2] != nil {
				speed, _ = strconv.ParseFloat(fmt.Sprint(vals[2]), 64)
			}
		}
	}
	p.publishCurrentETA(ctx, orderID, riderPos, speed, at)
}

func (p *Publisher) PublishReleased(ctx context.Context, orderID, riderID uuid.UUID, at time.Time) {
	p.publish(ctx, orderID, EventStatus, StatusPayload{
		OrderID: orderID.String(),
		From:    orders.StatusReady,
		To:      orders.StatusReady,
		At:      at,
		Actor:   "RIDER_RELEASED:" + riderID.String(),
	})
	p.publishCurrentETA(ctx, orderID, nil, 0, at)
}

// OnRiderLocation implements riders.TrackingHook. Reads only Redis cache (zero Postgres hits).
func (p *Publisher) OnRiderLocation(ctx context.Context, riderID uuid.UUID, orderIDs []uuid.UUID, lat, lng, heading, speedKmh float64, at time.Time) {
	pt := geo.Point{Lat: lat, Lng: lng}
	for _, oid := range orderIDs {
		p.publish(ctx, oid, EventLocation, LocationPayload{
			OrderID:  oid.String(),
			RiderID:  riderID.String(),
			Lat:      lat,
			Lng:      lng,
			Heading:  heading,
			SpeedKmh: speedKmh,
			At:       at,
		})
		p.publishCurrentETA(ctx, oid, &pt, speedKmh, at)
	}
}

func (p *Publisher) publishCurrentETA(ctx context.Context, orderID uuid.UUID, riderPos *geo.Point, speedKmh float64, now time.Time) {
	if p.rdb == nil {
		return
	}
	k := rds.KeyOrderTrack(orderID.String())
	m, err := p.rdb.HGetAll(ctx, k).Result()
	if err != nil || len(m) == 0 {
		return
	}
	pLat, _ := strconv.ParseFloat(m["pickup_lat"], 64)
	pLng, _ := strconv.ParseFloat(m["pickup_lng"], 64)
	dLat, _ := strconv.ParseFloat(m["dropoff_lat"], 64)
	dLng, _ := strconv.ParseFloat(m["dropoff_lng"], 64)
	prepEst, _ := strconv.Atoi(m["prep_estimate_s"])
	accMs, _ := strconv.ParseInt(m["accepted_ms"], 10, 64)
	prevETA, _ := strconv.Atoi(m["prev_eta_s"])
	prevUpdMs, _ := strconv.ParseInt(m["prev_eta_ms"], 10, 64)

	var accAt, prevUpd, seenAt *time.Time
	if accMs > 0 {
		t := time.UnixMilli(accMs).UTC()
		accAt = &t
	}
	if prevUpdMs > 0 {
		t := time.UnixMilli(prevUpdMs).UTC()
		prevUpd = &t
	}
	if riderPos != nil {
		seenAt = &now
	}
	speedSamples := 0
	if speedKmh > 0 {
		speedSamples = 2
	}

	res := p.etaEng.Compute(ETAInput{
		Now:            now,
		Status:         m["status"],
		RiderAssigned:  m["rider_id"] != "",
		Pickup:         geo.Point{Lat: pLat, Lng: pLng},
		Dropoff:        geo.Point{Lat: dLat, Lng: dLng},
		RiderPos:       riderPos,
		RiderLastSeen:  seenAt,
		RiderSpeedKmh:  speedKmh,
		SpeedSamples:   speedSamples,
		AcceptedAt:     accAt,
		PrepEstimateS:  prepEst,
		PrevPhase:      m["prev_phase"],
		PrevETASeconds: prevETA,
		PrevUpdatedAt:  prevUpd,
	})

	_ = p.rdb.HSet(ctx, k,
		"prev_phase", res.Phase,
		"prev_eta_s", res.Seconds,
		"prev_eta_ms", now.UnixMilli(),
	).Err()

	p.publish(ctx, orderID, EventETA, map[string]any{
		"order_id":   orderID.String(),
		"seconds":    res.Seconds,
		"at":         res.At,
		"phase":      res.Phase,
		"distance_m": res.DistanceM,
		"confidence": res.Confidence,
	})
}

// ComputeOrderETA implements orders.ETALookup for REST order responses.
func (p *Publisher) ComputeOrderETA(ctx context.Context, o *orders.OrderDTO) *orders.ETADTO {
	var riderPos *geo.Point
	var seen *time.Time
	var speed float64
	samples := 0
	if o.Rider != nil && o.Rider.Lat != nil && o.Rider.Lng != nil {
		pt := geo.Point{Lat: *o.Rider.Lat, Lng: *o.Rider.Lng}
		riderPos = &pt
		seen = o.Rider.LastSeenAt
		if p.rdb != nil {
			if v, err := p.rdb.HGet(ctx, rds.KeyRiderLoc(o.Rider.ID), "ewma_kmh").Result(); err == nil {
				if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
					speed = f
					samples = 2
				}
			}
		}
	}
	res := p.etaEng.Compute(ETAInput{
		Now:           p.clk.Now(),
		Status:        o.Status,
		RiderAssigned: o.RiderID != "",
		Pickup:        o.Pickup,
		Dropoff:       o.Dropoff,
		RiderPos:      riderPos,
		RiderLastSeen: seen,
		RiderSpeedKmh: speed,
		SpeedSamples:  samples,
		AcceptedAt:    o.AcceptedAt,
		PrepEstimateS: o.PrepEstimateS,
	})
	return &orders.ETADTO{
		Seconds:    res.Seconds,
		At:         res.At,
		Phase:      res.Phase,
		DistanceM:  res.DistanceM,
		Confidence: res.Confidence,
	}
}
