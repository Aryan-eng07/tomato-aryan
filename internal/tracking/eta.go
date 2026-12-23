package tracking

import (
	"math"
	"time"

	"github.com/tomato-live/tomato/internal/platform/geo"
)

const (
	PhasePreparing    = "PREPARING"
	PhaseSearching    = "SEARCHING"
	PhaseToRestaurant = "TO_RESTAURANT"
	PhaseToCustomer   = "TO_CUSTOMER"
	PhaseDone         = "DONE"

	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"

	DefaultSpeedKmh     = 20.0
	MinMovingSpeedKmh   = 3.0
	ClampMinSpeedKmh    = 10.0
	ClampMaxSpeedKmh    = 35.0
	PickupDwellS        = 90.0
	DropoffDwellS       = 60.0
	DefaultDispatchWait = 45.0
	MinPrepLeftS        = 60.0
)

// RoutingProvider abstracts distance calculation so OSRM/road routers can plug in later.
type RoutingProvider interface {
	DistanceMeters(from, to geo.Point) float64
}

// HaversineRouter multiplies great-circle distance by the urban road factor (1.3).
type HaversineRouter struct{}

func (HaversineRouter) DistanceMeters(from, to geo.Point) float64 {
	return geo.RoadDistanceMeters(from, to)
}

// ETAInput holds the inputs needed to compute a phase-aware, smoothed ETA.
type ETAInput struct {
	Now            time.Time
	Status         string // PLACED | ACCEPTED | READY | PICKED_UP | DELIVERED | CANCELLED
	RiderAssigned  bool
	Pickup         geo.Point
	Dropoff        geo.Point
	RiderPos       *geo.Point
	RiderLastSeen  *time.Time
	RiderSpeedKmh  float64 // smoothed EWMA speed if known
	SpeedSamples   int
	AcceptedAt     *time.Time
	PrepEstimateS  int
	DispatchWaitS  float64
	ExtraLegM      float64 // extra distance if batched behind an earlier drop
	ExtraDwellS    float64
	PrevPhase      string
	PrevETASeconds int
	PrevUpdatedAt  *time.Time
}

// ETAResult is emitted in Order JSON, SSE snapshots, and live `eta` events.
type ETAResult struct {
	Seconds    int       `json:"seconds"`
	At         time.Time `json:"at"`
	Phase      string    `json:"phase"`
	DistanceM  int       `json:"distance_m"`
	Confidence string    `json:"confidence"`
}

// ETAEngine computes phase-aware, jitter-smoothed delivery ETAs (§12.2).
type ETAEngine struct {
	router RoutingProvider
}

func NewETAEngine(router RoutingProvider) *ETAEngine {
	if router == nil {
		router = HaversineRouter{}
	}
	return &ETAEngine{router: router}
}

// Compute returns the ETA for the provided order state and rider telemetry.
func (e *ETAEngine) Compute(in ETAInput) ETAResult {
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	if in.Status == "DELIVERED" || in.Status == "CANCELLED" {
		return ETAResult{
			Seconds:    0,
			At:         in.Now,
			Phase:      PhaseDone,
			DistanceM:  0,
			Confidence: ConfidenceHigh,
		}
	}

	speedKmh := DefaultSpeedKmh
	speedKnown := false
	if in.SpeedSamples >= 2 && in.RiderSpeedKmh >= MinMovingSpeedKmh {
		speedKnown = true
		speedKmh = in.RiderSpeedKmh
		if speedKmh < ClampMinSpeedKmh {
			speedKmh = ClampMinSpeedKmh
		}
		if speedKmh > ClampMaxSpeedKmh {
			speedKmh = ClampMaxSpeedKmh
		}
	}
	speedMPS := speedKmh * 1000.0 / 3600.0

	dispatchWait := in.DispatchWaitS
	if dispatchWait <= 0 {
		dispatchWait = DefaultDispatchWait
	}
	prepEst := float64(in.PrepEstimateS)
	if prepEst <= 0 {
		prepEst = 600
	}

	var (
		phase     string
		rawS      float64
		distM     float64
		legPickup float64
	)
	tripM := e.router.DistanceMeters(in.Pickup, in.Dropoff)
	if in.RiderPos != nil {
		legPickup = e.router.DistanceMeters(*in.RiderPos, in.Pickup)
	} else {
		// Default fallback estimate when no rider position is available yet (~1.5 km road).
		legPickup = 1500
	}

	switch in.Status {
	case "PLACED", "ACCEPTED":
		phase = PhasePreparing
		prepLeft := prepEst
		if in.AcceptedAt != nil {
			elapsed := in.Now.Sub(*in.AcceptedAt).Seconds()
			prepLeft = math.Max(MinPrepLeftS, prepEst-elapsed)
		}
		distM = legPickup + tripM
		rawS = prepLeft + dispatchWait + (legPickup / speedMPS) + PickupDwellS + (tripM / speedMPS) + DropoffDwellS

	case "READY":
		if !in.RiderAssigned {
			phase = PhaseSearching
			distM = legPickup + tripM
			rawS = dispatchWait + (legPickup / speedMPS) + PickupDwellS + (tripM / speedMPS) + DropoffDwellS
		} else {
			phase = PhaseToRestaurant
			distM = legPickup + tripM + in.ExtraLegM
			rawS = (legPickup / speedMPS) + PickupDwellS + (tripM / speedMPS) + DropoffDwellS + (in.ExtraLegM / speedMPS) + in.ExtraDwellS
		}

	case "PICKED_UP":
		phase = PhaseToCustomer
		if in.RiderPos != nil {
			distM = e.router.DistanceMeters(*in.RiderPos, in.Dropoff) + in.ExtraLegM
		} else {
			distM = tripM + in.ExtraLegM
		}
		rawS = (distM / speedMPS) + DropoffDwellS + in.ExtraDwellS

	default:
		phase = PhaseSearching
		distM = tripM
		rawS = (tripM / speedMPS) + DropoffDwellS
	}

	if rawS < 0 {
		rawS = 0
	}

	// Smoothing: on phase change use raw; otherwise damp jitter 50/50 against decayed previous ETA.
	smoothedS := rawS
	if in.PrevPhase == phase && in.PrevETASeconds > 0 && in.PrevUpdatedAt != nil {
		elapsed := in.Now.Sub(*in.PrevUpdatedAt).Seconds()
		if elapsed < 0 {
			elapsed = 0
		}
		decayedPrev := math.Max(0, float64(in.PrevETASeconds)-elapsed)
		smoothedS = 0.5*rawS + 0.5*decayedPrev
	}
	if smoothedS < 0 {
		smoothedS = 0
	}

	confidence := ConfidenceLow
	if in.RiderPos != nil && in.RiderLastSeen != nil {
		if in.Now.Sub(*in.RiderLastSeen) < 15*time.Second && speedKnown {
			confidence = ConfidenceHigh
		} else {
			confidence = ConfidenceMedium
		}
	}

	secs := int(math.Round(smoothedS))
	if secs < 0 {
		secs = 0
	}
	return ETAResult{
		Seconds:    secs,
		At:         in.Now.Add(time.Duration(secs) * time.Second).UTC(),
		Phase:      phase,
		DistanceM:  int(math.Round(distM)),
		Confidence: confidence,
	}
}
