package dispatch

import (
	"testing"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/platform/geo"
)

func TestEvaluateBatch_EligibleAndIneligible(t *testing.T) {
	pickup := geo.Point{Lat: 12.9716, Lng: 77.5946}
	dropA := geo.OffsetMeters(pickup, 1800, 0)
	dropBClose := geo.OffsetMeters(dropA, 400, 45)
	dropBFar := geo.OffsetMeters(pickup, 4000, 180)
	riderPos := geo.OffsetMeters(pickup, 200, 90)

	existing := ActiveOrderRef{
		OrderID: uuid.New(),
		Status:  "READY",
		Pickup:  pickup,
		Dropoff: dropA,
	}

	plan := EvaluateBatch(riderPos, existing, uuid.New(), pickup, dropBClose, false)
	if !plan.Eligible {
		t.Fatalf("expected close dropoffs from same restaurant to be batch-eligible")
	}
	if plan.BonusM != BatchBonusNormalM {
		t.Fatalf("got bonus %v want %v", plan.BonusM, BatchBonusNormalM)
	}

	// Opposite direction 4km dropoff must fail normal detour limit.
	planFar := EvaluateBatch(riderPos, existing, uuid.New(), pickup, dropBFar, false)
	if planFar.Eligible {
		t.Fatalf("expected opposite-direction order to exceed batch detour limit")
	}

	// Rider > 300 m away after PICKED_UP must not batch.
	existingPicked := existing
	existingPicked.Status = "PICKED_UP"
	farRider := geo.OffsetMeters(pickup, 600, 0)
	planPicked := EvaluateBatch(farRider, existingPicked, uuid.New(), pickup, dropBClose, false)
	if planPicked.Eligible {
		t.Fatalf("expected picked-up rider >300m from restaurant to be ineligible for batching")
	}
}

func TestClassifyPressureAndRadiusForRound(t *testing.T) {
	_, lvl, mult := ClassifyPressure(1, 2)
	if lvl != SurgeNormal || mult != 1.0 {
		t.Fatalf("expected NORMAL/1.0, got %s/%v", lvl, mult)
	}
	_, lvl, mult = ClassifyPressure(2, 2)
	if lvl != SurgeBusy || mult != 1.2 {
		t.Fatalf("expected BUSY/1.2, got %s/%v", lvl, mult)
	}
	_, lvl, mult = ClassifyPressure(4, 2)
	if lvl != SurgeHigh || mult != 1.5 {
		t.Fatalf("expected SURGE/1.5, got %s/%v", lvl, mult)
	}

	radii := []float64{5, 8, 12}
	if r := RadiusForRound(radii, 0, false); r != 5 {
		t.Fatalf("expected 5km, got %v", r)
	}
	if r := RadiusForRound(radii, 0, true); r != 8 {
		t.Fatalf("expected surge round 0 to step up to 8km, got %v", r)
	}
}
