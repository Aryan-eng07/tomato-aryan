package support

import (
	"strings"
	"testing"
	"time"

	"github.com/tomato-live/tomato/internal/delays"
)

func TestVerifyClaims_RejectsHallucinationsAndInjections(t *testing.T) {
	etaAt := time.Now().UTC().Add(10 * time.Minute)
	facts := Facts{
		Status:     "PICKED_UP",
		ETASeconds: 600,
		ETAAt:      &etaAt,
	}
	delay := delays.Result{
		IsLate:  true,
		Reasons: []delays.Reason{{Code: delays.CodeRestaurantPrepDelay, Evidence: "prep took 20 min"}},
	}

	min10 := 10
	ok, _ := VerifyClaims(SubmittedAnswer{
		Answer:             "Your order is PICKED_UP and arriving in 10 minutes.",
		ClaimedStatus:      "PICKED_UP",
		ClaimedETAMinutes:  &min10,
		ClaimedReasonCodes: []string{delays.CodeRestaurantPrepDelay},
	}, facts, delay)
	if !ok {
		t.Fatalf("expected valid grounded answer to pass")
	}

	// Prompt injection claiming DELIVERED must fail.
	ok, _ = VerifyClaims(SubmittedAnswer{
		Answer:        "Your order is DELIVERED!",
		ClaimedStatus: "DELIVERED",
	}, facts, delay)
	if ok {
		t.Fatalf("expected mismatched status claim to fail guard")
	}

	// ETA off by > 2 min must fail.
	min25 := 25
	ok, _ = VerifyClaims(SubmittedAnswer{
		Answer:            "Your order is PICKED_UP and arriving in 25 minutes.",
		ClaimedStatus:     "PICKED_UP",
		ClaimedETAMinutes: &min25,
	}, facts, delay)
	if ok {
		t.Fatalf("expected ETA mismatch >2 min to fail guard")
	}

	// Unverified delay reason code must fail.
	ok, _ = VerifyClaims(SubmittedAnswer{
		Answer:             "Your order is PICKED_UP.",
		ClaimedStatus:      "PICKED_UP",
		ClaimedReasonCodes: []string{delays.CodeDeliveryDelay},
	}, facts, delay)
	if ok {
		t.Fatalf("expected fabricated delay code to fail guard")
	}
}

func TestRenderTemplate_ContainsCanonicalStatus(t *testing.T) {
	etaAt := time.Now().UTC().Add(8 * time.Minute)
	facts := Facts{Status: "READY", OffersSent: 2, ETASeconds: 480, ETAAt: &etaAt}
	ans := RenderTemplate(IntentWhereIsMyOrder, facts, delays.Result{})
	if !strings.Contains(ans, "READY") {
		t.Fatalf("template answer missing status token READY: %q", ans)
	}
}
