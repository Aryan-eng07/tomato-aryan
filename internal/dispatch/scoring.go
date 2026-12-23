package dispatch

import (
	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/platform/geo"
)

const (
	MaxBatchPickupGapM      = 500.0
	MaxRiderFromPickupM     = 300.0
	MaxBatchDetourNormalM   = 1500.0
	MaxBatchDetourSurgeM    = 3000.0
	MaxBatchDelayExistingS  = 300.0 // 5 minutes
	BatchBonusNormalM       = 500.0
	BatchBonusSurgeM        = 1500.0
	DefaultBatchSpeedMPS    = 20.0 * 1000.0 / 3600.0
	BatchDropoffDwellS      = 60.0
)

// RouteStop describes a stop along a batched rider route.
type RouteStop struct {
	Kind    string  `json:"kind"` // PICKUP | DROPOFF
	OrderID string  `json:"order_id"`
	Lat     float64 `json:"lat"`
	Lng     float64 `json:"lng"`
}

// ActiveOrderRef captures an existing assigned order held by a candidate rider.
type ActiveOrderRef struct {
	OrderID      uuid.UUID
	Status       string // READY | PICKED_UP
	Pickup       geo.Point
	Dropoff      geo.Point
}

// BatchPlan captures the decision to batch new order B with a rider's existing order A.
type BatchPlan struct {
	Eligible         bool
	BatchWithOrderID uuid.UUID
	BonusM           float64
	DetourM          float64
	Stops            []RouteStop
}

// EvaluateBatch checks whether rider (at riderPos) currently carrying existing order A
// is eligible to batch new READY order B per IMPLEMENTATION_PLAN.md section 15.2.
func EvaluateBatch(riderPos geo.Point, existing ActiveOrderRef, newOrderID uuid.UUID, newPickup, newDropoff geo.Point, isSurge bool) BatchPlan {
	// If A is already picked up, rider must still be within 300 m of the restaurant.
	if existing.Status == "PICKED_UP" && geo.HaversineMeters(riderPos, existing.Pickup) > MaxRiderFromPickupM {
		return BatchPlan{Eligible: false}
	}

	// Pickups must be within 500 m.
	if geo.HaversineMeters(existing.Pickup, newPickup) > MaxBatchPickupGapM {
		return BatchPlan{Eligible: false}
	}

	// Direct road distance for A alone vs B alone.
	directA := geo.RoadDistanceMeters(newPickup, existing.Dropoff)
	directB := geo.RoadDistanceMeters(newPickup, newDropoff)

	// Option 1: drop A first, then B.
	opt1AB := directA + geo.RoadDistanceMeters(existing.Dropoff, newDropoff)
	detour1 := opt1AB - directB
	delayA1 := 0.0

	// Option 2: drop B first, then A.
	opt2BA := directB + geo.RoadDistanceMeters(newDropoff, existing.Dropoff)
	detour2 := opt2BA - directA
	delayA2 := ((opt2BA - directA) / DefaultBatchSpeedMPS) + BatchDropoffDwellS

	maxDetour := MaxBatchDetourNormalM
	bonus := BatchBonusNormalM
	if isSurge {
		maxDetour = MaxBatchDetourSurgeM
		bonus = BatchBonusSurgeM
	}

	// Pick the best feasible ordering.
	opt1OK := detour1 <= maxDetour && delayA1 <= MaxBatchDelayExistingS
	opt2OK := detour2 <= maxDetour && delayA2 <= MaxBatchDelayExistingS

	if !opt1OK && !opt2OK {
		return BatchPlan{Eligible: false}
	}

	var (
		chosenDetour float64
		stops        []RouteStop
	)
	if opt1OK && (!opt2OK || opt1AB <= opt2BA) {
		chosenDetour = detour1
		stops = []RouteStop{
			{Kind: "PICKUP", OrderID: newOrderID.String(), Lat: newPickup.Lat, Lng: newPickup.Lng},
			{Kind: "DROPOFF", OrderID: existing.OrderID.String(), Lat: existing.Dropoff.Lat, Lng: existing.Dropoff.Lng},
			{Kind: "DROPOFF", OrderID: newOrderID.String(), Lat: newDropoff.Lat, Lng: newDropoff.Lng},
		}
	} else {
		chosenDetour = detour2
		stops = []RouteStop{
			{Kind: "PICKUP", OrderID: newOrderID.String(), Lat: newPickup.Lat, Lng: newPickup.Lng},
			{Kind: "DROPOFF", OrderID: newOrderID.String(), Lat: newDropoff.Lat, Lng: newDropoff.Lng},
			{Kind: "DROPOFF", OrderID: existing.OrderID.String(), Lat: existing.Dropoff.Lat, Lng: existing.Dropoff.Lng},
		}
	}

	return BatchPlan{
		Eligible:         true,
		BatchWithOrderID: existing.OrderID,
		BonusM:           bonus,
		DetourM:          chosenDetour,
		Stops:            stops,
	}
}

// EffectiveDistanceM computes nearest-first score with capped batching bonus.
func EffectiveDistanceM(straightDistanceM, batchBonusM float64) float64 {
	d := straightDistanceM*geo.RoadFactor - batchBonusM
	if d < 0 {
		return 0
	}
	return d
}

// RadiusForRound selects the search radius in km; surge steps up one round sooner.
func RadiusForRound(radiiKM []float64, round int, isSurge bool) float64 {
	if len(radiiKM) == 0 {
		return 5.0
	}
	idx := round
	if isSurge {
		idx++
	}
	if idx < 0 {
		idx = 0
	}
	if idx >= len(radiiKM) {
		idx = len(radiiKM) - 1
	}
	return radiiKM[idx]
}
