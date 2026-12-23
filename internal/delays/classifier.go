package delays

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/jobs"
)

// Canonical delay reason codes matching §14.3.
const (
	CodePaymentDelay        = "PAYMENT_DELAY"
	CodeRestaurantPrepDelay = "RESTAURANT_PREP_DELAY"
	CodeDispatchDelay       = "DISPATCH_DELAY"
	CodeRiderPickupDelay    = "RIDER_PICKUP_DELAY"
	CodeDeliveryDelay       = "DELIVERY_DELAY"

	SubRiderWaiting   = "RIDER_WAITING_FOR_FOOD"
	SubNoRidersRadius = "NO_RIDERS_IN_RADIUS"
	SubOffersExpired  = "OFFERS_EXPIRED"
	SubHighDemand     = "HIGH_DEMAND"
	SubRiderFar       = "RIDER_FAR"
	SubRiderStationry = "RIDER_STATIONARY"
	SubRiderOffline   = "RIDER_OFFLINE"
	SubBatchedRoute   = "BATCHED_ROUTE"
)

// Reason is a structured delay cause with human-readable evidence.
type Reason struct {
	Code     string  `json:"code"`
	OverrunS float64 `json:"overrun_s,omitempty"`
	Evidence string  `json:"evidence"`
}

// Result is the persisted delay classification for an order.
type Result struct {
	OrderID         string    `json:"order_id"`
	IsLate          bool      `json:"is_late"`
	AtRisk          bool      `json:"at_risk"`
	MinutesLate     int       `json:"minutes_late"`
	PrimaryReason   *string   `json:"primary_reason"`
	Reasons         []Reason  `json:"reasons"`
	SuggestedAction string    `json:"suggested_action,omitempty"`
	ClassifiedAt    time.Time `json:"classified_at"`
}

// OrderFacts holds timestamps and telemetry for pure rule-based classification.
type OrderFacts struct {
	OrderID            uuid.UUID
	Status             string
	CreatedAt          time.Time
	PaidAt             *time.Time
	AcceptedAt         *time.Time
	ReadyAt            *time.Time
	AssignedAt         *time.Time
	PickedUpAt         *time.Time
	DeliveredAt        *time.Time
	PromisedDeliveryAt time.Time
	PrepEstimateS      int
	ETA                *time.Time
	Pickup             geo.Point
	Dropoff            geo.Point

	NoRidersRounds  int
	OffersExpired   int
	HighDemand      bool
	RiderDistAtAsgn float64 // meters, 0 if unknown
	RiderWaiting    bool
	RiderStationary bool
	RiderOffline    bool
	BatchedRoute    bool
	Now             time.Time
}

const (
	defaultSpeedMPS     = 20.0 * 1000.0 / 3600.0
	pickupDwellS        = 90.0
	dropoffDwellS       = 60.0
	maxPaymentWaitS     = 120.0
	maxDispatchWaitS    = 120.0
	contributingMinOver = 120.0 // > 2 min overrun lists a stage as contributing
)

// Classify runs the deterministic stage-overrun algorithm (§14.3).
func Classify(f OrderFacts) Result {
	now := f.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	refEnd := now
	if f.DeliveredAt != nil {
		refEnd = *f.DeliveredAt
	}

	isLate := false
	minutesLate := 0
	if f.Status != "CANCELLED" && refEnd.After(f.PromisedDeliveryAt) {
		isLate = true
		minutesLate = int(math.Ceil(refEnd.Sub(f.PromisedDeliveryAt).Minutes()))
	}

	atRisk := false
	if !isLate && f.Status != "DELIVERED" && f.Status != "CANCELLED" && f.ETA != nil {
		if f.ETA.After(f.PromisedDeliveryAt.Add(3 * time.Minute)) {
			atRisk = true
		}
	}

	type stageEval struct {
		code     string
		overrunS float64
		evidence string
	}
	var stages []stageEval

	// 1. Payment stage (expected <= 2 min).
	payEnd := now
	if f.PaidAt != nil {
		payEnd = *f.PaidAt
	}
	if f.Status != "CANCELLED" && (f.PaidAt != nil || f.Status == "PLACED") {
		actual := payEnd.Sub(f.CreatedAt).Seconds()
		over := actual - maxPaymentWaitS
		if over > 0 {
			stages = append(stages, stageEval{
				code:     CodePaymentDelay,
				overrunS: over,
				evidence: fmt.Sprintf("payment took %.1f min (expected <= 2 min)", actual/60.0),
			})
		}
	}

	// 2. Kitchen prep stage (expected prep_estimate_s).
	if f.AcceptedAt != nil {
		prepEnd := now
		if f.ReadyAt != nil {
			prepEnd = *f.ReadyAt
		}
		actual := prepEnd.Sub(*f.AcceptedAt).Seconds()
		expected := float64(f.PrepEstimateS)
		if expected <= 0 {
			expected = 600
		}
		over := actual - expected
		if over > 0 {
			ev := fmt.Sprintf("prep took %.1f min vs %.1f min estimate", actual/60.0, expected/60.0)
			if f.RiderWaiting {
				ev += " (RIDER_WAITING_FOR_FOOD)"
			}
			stages = append(stages, stageEval{
				code:     CodeRestaurantPrepDelay,
				overrunS: over,
				evidence: ev,
			})
		}
	}

	// 3. Dispatch stage (expected <= 2 min).
	if f.ReadyAt != nil {
		dispEnd := now
		if f.AssignedAt != nil {
			dispEnd = *f.AssignedAt
		}
		actual := dispEnd.Sub(*f.ReadyAt).Seconds()
		over := actual - maxDispatchWaitS
		if over > 0 {
			ev := fmt.Sprintf("dispatch took %.1f min (expected <= 2 min)", actual/60.0)
			var tags []string
			if f.NoRidersRounds > 0 {
				tags = append(tags, fmt.Sprintf("%s:%d", SubNoRidersRadius, f.NoRidersRounds))
			}
			if f.OffersExpired > 0 {
				tags = append(tags, fmt.Sprintf("%s:%d", SubOffersExpired, f.OffersExpired))
			}
			if f.HighDemand {
				tags = append(tags, SubHighDemand)
			}
			if len(tags) > 0 {
				ev += fmt.Sprintf(" [%v]", tags)
			}
			stages = append(stages, stageEval{
				code:     CodeDispatchDelay,
				overrunS: over,
				evidence: ev,
			})
		}
	}

	// 4. Pickup stage (expected d(rider, pickup)/v + dwell).
	if f.AssignedAt != nil {
		puEnd := now
		if f.PickedUpAt != nil {
			puEnd = *f.PickedUpAt
		}
		actual := puEnd.Sub(*f.AssignedAt).Seconds()
		dist := f.RiderDistAtAsgn
		if dist <= 0 {
			dist = 1500
		}
		expected := (dist*geo.RoadFactor)/defaultSpeedMPS + pickupDwellS
		over := actual - expected
		if over > 0 {
			ev := fmt.Sprintf("pickup took %.1f min vs %.1f min expected", actual/60.0, expected/60.0)
			if f.RiderDistAtAsgn > 3000 {
				ev += " (RIDER_FAR)"
			}
			if f.RiderStationary {
				ev += " (RIDER_STATIONARY)"
			}
			if f.RiderOffline {
				ev += " (RIDER_OFFLINE)"
			}
			stages = append(stages, stageEval{
				code:     CodeRiderPickupDelay,
				overrunS: over,
				evidence: ev,
			})
		}
	}

	// 5. Delivery stage (expected d(pickup, dropoff)/v + dwell).
	if f.PickedUpAt != nil {
		delEnd := now
		if f.DeliveredAt != nil {
			delEnd = *f.DeliveredAt
		}
		actual := delEnd.Sub(*f.PickedUpAt).Seconds()
		expected := geo.RoadDistanceMeters(f.Pickup, f.Dropoff)/defaultSpeedMPS + dropoffDwellS
		over := actual - expected
		if over > 0 {
			ev := fmt.Sprintf("delivery leg took %.1f min vs %.1f min expected", actual/60.0, expected/60.0)
			if f.RiderStationary {
				ev += " (RIDER_STATIONARY)"
			}
			if f.RiderOffline {
				ev += " (RIDER_OFFLINE)"
			}
			if f.BatchedRoute {
				ev += " (BATCHED_ROUTE)"
			}
			stages = append(stages, stageEval{
				code:     CodeDeliveryDelay,
				overrunS: over,
				evidence: ev,
			})
		}
	}

	sort.Slice(stages, func(i, j int) bool {
		return stages[i].overrunS > stages[j].overrunS
	})

	reasons := make([]Reason, 0, len(stages))
	var primary *string
	for i, st := range stages {
		if i == 0 && (isLate || atRisk || st.overrunS > contributingMinOver) {
			code := st.code
			primary = &code
			reasons = append(reasons, Reason{Code: st.code, OverrunS: st.overrunS, Evidence: st.evidence})
			continue
		}
		if st.overrunS > contributingMinOver {
			reasons = append(reasons, Reason{Code: st.code, OverrunS: st.overrunS, Evidence: st.evidence})
		}
	}

	suggested := ""
	if primary != nil {
		suggested = suggestedAction(*primary)
	}

	return Result{
		OrderID:         f.OrderID.String(),
		IsLate:          isLate,
		AtRisk:          atRisk,
		MinutesLate:     minutesLate,
		PrimaryReason:   primary,
		Reasons:         reasons,
		SuggestedAction: suggested,
		ClassifiedAt:    now,
	}
}

func suggestedAction(code string) string {
	switch code {
	case CodePaymentDelay:
		return "Check payment webhook delivery or prompt customer to complete payment."
	case CodeRestaurantPrepDelay:
		return "Contact restaurant kitchen to confirm prep status and revise ETA."
	case CodeDispatchDelay:
		return "Expand search radius or manually reassign via /api/ops/orders/:id/reassign."
	case CodeRiderPickupDelay:
		return "Call rider to verify pickup progress; release if rider remains stationary or offline."
	case CodeDeliveryDelay:
		return "Monitor rider route and proactively notify customer of updated ETA."
	default:
		return ""
	}
}

// Service persists delay classifications for active and recently delivered orders.
type Service struct {
	pool *pgxpool.Pool
	clk  clock.Clock
}

func NewService(pool *pgxpool.Pool, clk clock.Clock) *Service {
	if clk == nil {
		clk = clock.RealClock{}
	}
	return &Service{pool: pool, clk: clk}
}

// ClassifyOrder loads facts from Postgres and runs the deterministic classifier.
func (s *Service) ClassifyOrder(ctx context.Context, orderID uuid.UUID) (Result, error) {
	var f OrderFacts
	err := s.pool.QueryRow(ctx, `
		SELECT o.id, o.status, o.created_at, o.paid_at, o.accepted_at, o.ready_at,
			o.assigned_at, o.picked_up_at, o.delivered_at, o.promised_delivery_at,
			o.prep_estimate_s, r.lat, r.lng, o.dropoff_lat, o.dropoff_lng,
			(SELECT count(*) FROM order_events e WHERE e.order_id = o.id AND e.kind = 'NO_RIDERS_IN_RADIUS'),
			(SELECT count(*) FROM dispatch_offers f WHERE f.order_id = o.id AND f.status = 'EXPIRED'),
			COALESCE((SELECT f.pickup_distance_m FROM dispatch_offers f WHERE f.order_id = o.id AND f.status = 'ACCEPTED' LIMIT 1), 0),
			COALESCE((SELECT f.batch_with_order_id IS NOT NULL FROM dispatch_offers f WHERE f.order_id = o.id AND f.status = 'ACCEPTED' LIMIT 1), false),
			COALESCE((SELECT f.surge_level = 'SURGE' FROM dispatch_offers f WHERE f.order_id = o.id ORDER BY f.created_at DESC LIMIT 1), false),
			COALESCE((SELECT rd.presence = 'OFFLINE' FROM riders rd WHERE rd.id = o.rider_id), false)
		FROM orders o
		JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = $1
	`, orderID).Scan(
		&f.OrderID, &f.Status, &f.CreatedAt, &f.PaidAt, &f.AcceptedAt, &f.ReadyAt,
		&f.AssignedAt, &f.PickedUpAt, &f.DeliveredAt, &f.PromisedDeliveryAt,
		&f.PrepEstimateS, &f.Pickup.Lat, &f.Pickup.Lng, &f.Dropoff.Lat, &f.Dropoff.Lng,
		&f.NoRidersRounds, &f.OffersExpired, &f.RiderDistAtAsgn, &f.BatchedRoute, &f.HighDemand, &f.RiderOffline,
	)
	if err != nil {
		return Result{}, err
	}
	f.Now = s.clk.Now()
	return Classify(f), nil
}

// ClassifyActiveAndRecent runs every 30 s and upserts order_delays.
func (s *Service) ClassifyActiveAndRecent(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM orders
		WHERE status NOT IN ('DELIVERED','CANCELLED')
			OR (status = 'DELIVERED' AND delivered_at >= now() - interval '1 hour')
		LIMIT 500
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

	updated := 0
	for _, id := range ids {
		res, err := s.ClassifyOrder(ctx, id)
		if err != nil {
			continue
		}
		reasonsJSON, _ := json.Marshal(res.Reasons)
		_, err = s.pool.Exec(ctx, `
			INSERT INTO order_delays (order_id, is_late, at_risk, minutes_late, primary_reason, reasons, classified_at)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)
			ON CONFLICT (order_id) DO UPDATE SET
				is_late = EXCLUDED.is_late,
				at_risk = EXCLUDED.at_risk,
				minutes_late = EXCLUDED.minutes_late,
				primary_reason = EXCLUDED.primary_reason,
				reasons = EXCLUDED.reasons,
				classified_at = EXCLUDED.classified_at
		`, id, res.IsLate, res.AtRisk, res.MinutesLate, res.PrimaryReason, reasonsJSON, res.ClassifiedAt)
		if err == nil {
			updated++
		}
	}
	return updated, nil
}

// DelayClassifyWorker is the River periodic job worker running every 30s.
type DelayClassifyWorker struct {
	river.WorkerDefaults[jobs.DelayClassifyArgs]
	svc *Service
}

func NewDelayClassifyWorker(svc *Service) *DelayClassifyWorker {
	return &DelayClassifyWorker{svc: svc}
}

func (w *DelayClassifyWorker) Work(ctx context.Context, _ *river.Job[jobs.DelayClassifyArgs]) error {
	_, err := w.svc.ClassifyActiveAndRecent(ctx)
	return err
}
