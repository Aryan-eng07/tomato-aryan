package tracking

import (
	"testing"
	"time"

	"github.com/tomato-live/tomato/internal/platform/geo"
)

func TestETAEngine_ApproachingRiderDecreases(t *testing.T) {
	eng := NewETAEngine(nil)
	now := time.Unix(1700000000, 0).UTC()
	pickup := geo.Point{Lat: 12.9716, Lng: 77.5946}
	dropoff := geo.Point{Lat: 12.9896, Lng: 77.5946} // ~2 km north

	var prev ETAInput
	prevETA := 0
	for step := 0; step < 5; step++ {
		frac := float64(step) * 0.2
		riderPos := geo.Point{Lat: pickup.Lat + (dropoff.Lat-pickup.Lat)*frac, Lng: pickup.Lng}
		seen := now.Add(time.Duration(step*30) * time.Second)
		in := ETAInput{
			Now:            seen,
			Status:         "PICKED_UP",
			RiderAssigned:  true,
			Pickup:         pickup,
			Dropoff:        dropoff,
			RiderPos:       &riderPos,
			RiderLastSeen:  &seen,
			RiderSpeedKmh:  20,
			SpeedSamples:   3,
			PrevPhase:      prev.PrevPhase,
			PrevETASeconds: prev.PrevETASeconds,
			PrevUpdatedAt:  prev.PrevUpdatedAt,
		}
		res := eng.Compute(in)
		if res.Seconds < 0 {
			t.Fatalf("ETA must never be negative, got %d", res.Seconds)
		}
		if res.Phase != PhaseToCustomer {
			t.Fatalf("got phase %s want TO_CUSTOMER", res.Phase)
		}
		if res.Confidence != ConfidenceHigh {
			t.Fatalf("got confidence %s want high", res.Confidence)
		}
		if step > 0 && res.Seconds >= prevETA {
			t.Fatalf("step %d: expected ETA to drop from %d, got %d", step, prevETA, res.Seconds)
		}
		prevETA = res.Seconds
		prev.PrevPhase = res.Phase
		prev.PrevETASeconds = res.Seconds
		tCopy := seen
		prev.PrevUpdatedAt = &tCopy
	}
}

func TestETAEngine_SanityAndDone(t *testing.T) {
	eng := NewETAEngine(nil)
	now := time.Now().UTC()
	pickup := geo.Point{Lat: 12.9716, Lng: 77.5946}
	dropoff := geo.OffsetMeters(pickup, 2000, 0)

	// 2 km * 1.3 = 2.6 km @ 20 km/h (~468s) + 60s dwell ~= 528s (~9 min).
	res := eng.Compute(ETAInput{
		Now:           now,
		Status:        "PICKED_UP",
		RiderAssigned: true,
		Pickup:        pickup,
		Dropoff:       dropoff,
		RiderPos:      &pickup,
		RiderLastSeen: &now,
	})
	if res.Seconds < 480 || res.Seconds > 580 {
		t.Fatalf("expected ~528s for 2km delivery, got %ds", res.Seconds)
	}
	if res.Confidence != ConfidenceMedium {
		t.Fatalf("expected medium confidence when speed unknown, got %s", res.Confidence)
	}

	done := eng.Compute(ETAInput{Now: now, Status: "DELIVERED"})
	if done.Seconds != 0 || done.Phase != PhaseDone {
		t.Fatalf("expected DONE/0s, got %+v", done)
	}
}
