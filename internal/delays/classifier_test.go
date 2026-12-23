package delays

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/platform/geo"
)

func TestClassify_PrimaryAndContributingReasons(t *testing.T) {
	base := time.Unix(1700000000, 0).UTC()
	paid := base.Add(30 * time.Second)
	accepted := paid
	ready := accepted.Add(22 * time.Minute) // 12 min overrun vs 10 min prep
	assigned := ready.Add(6 * time.Minute)  // 4 min overrun vs 2 min dispatch
	promised := base.Add(25 * time.Minute)
	now := base.Add(32 * time.Minute)

	res := Classify(OrderFacts{
		OrderID:            uuid.New(),
		Status:             "READY",
		CreatedAt:          base,
		PaidAt:             &paid,
		AcceptedAt:         &accepted,
		ReadyAt:            &ready,
		AssignedAt:         &assigned,
		PromisedDeliveryAt: promised,
		PrepEstimateS:      600,
		Pickup:             geo.Point{Lat: 12.9716, Lng: 77.5946},
		Dropoff:            geo.Point{Lat: 12.9850, Lng: 77.6050},
		NoRidersRounds:     3,
		OffersExpired:      1,
		RiderWaiting:       true,
		Now:                now,
	})

	if !res.IsLate || res.MinutesLate != 7 {
		t.Fatalf("expected late by 7 min, got isLate=%v min=%d", res.IsLate, res.MinutesLate)
	}
	if res.PrimaryReason == nil || *res.PrimaryReason != CodeRestaurantPrepDelay {
		t.Fatalf("expected RESTAURANT_PREP_DELAY primary reason, got %v", res.PrimaryReason)
	}
	if len(res.Reasons) < 2 {
		t.Fatalf("expected contributing dispatch delay reason too, got %+v", res.Reasons)
	}
}
