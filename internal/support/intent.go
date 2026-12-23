package support

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/tomato-live/tomato/internal/delays"
	"github.com/tomato-live/tomato/internal/orders"
)

// Intent categories returned by POST /api/support/ask.
const (
	IntentWhereIsMyOrder = "WHERE_IS_MY_ORDER"
	IntentWhyLate        = "WHY_LATE"
	IntentETA            = "ETA"
	IntentRiderAssigned  = "RIDER_ASSIGNED"
	IntentPrice          = "PRICE"
	IntentOther          = "OTHER"
)

// ClassifyIntent maps a customer question to one of the canonical support intents.
func ClassifyIntent(question string) string {
	q := strings.ToLower(strings.TrimSpace(question))
	switch {
	case strings.Contains(q, "price") || strings.Contains(q, "cost") || strings.Contains(q, "total") || strings.Contains(q, "amount") || strings.Contains(q, "bill") || strings.Contains(q, "how much") || strings.Contains(q, "charge") || strings.Contains(q, "paid"):
		return IntentPrice
	case strings.Contains(q, "late") || strings.Contains(q, "delay") || strings.Contains(q, "taking so long") || strings.Contains(q, "slow"):
		return IntentWhyLate
	case strings.Contains(q, "eta") || strings.Contains(q, "when") || strings.Contains(q, "how long") || strings.Contains(q, "arrive") || strings.Contains(q, "reach"):
		return IntentETA
	case strings.Contains(q, "rider") || strings.Contains(q, "driver") || strings.Contains(q, "assigned") || strings.Contains(q, "who"):
		return IntentRiderAssigned
	case strings.Contains(q, "where") || strings.Contains(q, "status") || strings.Contains(q, "track") || strings.Contains(q, "order"):
		return IntentWhereIsMyOrder
	default:
		return IntentOther
	}
}

// Facts is the authoritative server-built data bundle attached to every support response.
type Facts struct {
	Status             string     `json:"status"`
	DispatchStatus     string     `json:"dispatch_status"`
	PaymentStatus      string     `json:"payment_status"`
	ETASeconds         int        `json:"eta_seconds"`
	ETAAt              *time.Time `json:"eta_at,omitempty"`
	Rider              RiderFacts `json:"rider"`
	PromisedDeliveryAt time.Time  `json:"promised_delivery_at"`
	IsLate             bool       `json:"is_late"`
	OffersSent         int        `json:"offers_sent,omitempty"`
	Total              float64    `json:"total,omitempty"`
	Subtotal           float64    `json:"subtotal,omitempty"`
	DeliveryFee        float64    `json:"delivery_fee,omitempty"`
	Currency           string     `json:"currency,omitempty"`
	ItemsSummary       string     `json:"items_summary,omitempty"`
}

type RiderFacts struct {
	Assigned  bool `json:"assigned"`
	DistanceM int  `json:"distance_m,omitempty"`
	LastSeenS int  `json:"last_seen_s,omitempty"`
}

// SubmittedAnswer represents the structured output emitted by the LLM via submit_answer.
type SubmittedAnswer struct {
	Answer             string   `json:"answer"`
	ClaimedStatus      string   `json:"claimed_status"`
	ClaimedETAMinutes  *int     `json:"claimed_eta_minutes,omitempty"`
	ClaimedReasonCodes []string `json:"claimed_reason_codes"`
}

// VerifyClaims checks every factual claim from the LLM against server-computed truth (§14.2 step 4).
// Returns (true, "") on success, or (false, reason) when any check fails.
func VerifyClaims(sub SubmittedAnswer, facts Facts, delay delays.Result) (bool, string) {
	if strings.TrimSpace(sub.Answer) == "" {
		return false, "empty answer"
	}
	if !strings.EqualFold(strings.TrimSpace(sub.ClaimedStatus), facts.Status) {
		return false, fmt.Sprintf("claimed_status %q != actual %q", sub.ClaimedStatus, facts.Status)
	}
	// Canonical status token must appear in the answer text itself.
	if !strings.Contains(strings.ToUpper(sub.Answer), facts.Status) {
		return false, fmt.Sprintf("answer missing canonical status token %s", facts.Status)
	}
	if sub.ClaimedETAMinutes != nil {
		actualMin := int(math.Round(float64(facts.ETASeconds) / 60.0))
		diff := actualMin - *sub.ClaimedETAMinutes
		if diff < 0 {
			diff = -diff
		}
		if diff > 2 {
			return false, fmt.Sprintf("claimed_eta_minutes %d differs from actual %d by >2 min", *sub.ClaimedETAMinutes, actualMin)
		}
	}
	if len(sub.ClaimedReasonCodes) > 0 {
		allowed := make(map[string]bool, len(delay.Reasons))
		for _, r := range delay.Reasons {
			allowed[r.Code] = true
		}
		for _, c := range sub.ClaimedReasonCodes {
			if !allowed[c] {
				return false, fmt.Sprintf("claimed_reason_code %q not present in delay analysis", c)
			}
		}
	}
	return true, ""
}

// RenderTemplate builds a deterministic, fully grounded customer answer from real facts.
func RenderTemplate(intent string, facts Facts, delay delays.Result) string {
	etaMin := int(math.Round(float64(facts.ETASeconds) / 60.0))
	etaTime := ""
	if facts.ETAAt != nil {
		etaTime = facts.ETAAt.UTC().Format("15:04 UTC")
	}

	if intent == IntentOther {
		return fmt.Sprintf("I'm sorry, I can only help with questions about your order (status, ETA, rider assignment, delays, or price). Your order is currently %s — feel free to ask about any of those!", facts.Status)
	}

	if intent == IntentPrice {
		if facts.ItemsSummary != "" {
			return fmt.Sprintf("Your order is %s. Total: ₹%.2f (%s). Payment status: %s.", facts.Status, facts.Total, facts.ItemsSummary, facts.PaymentStatus)
		}
		return fmt.Sprintf("Your order is %s. Total: ₹%.2f (subtotal ₹%.2f, delivery fee ₹%.2f). Payment status: %s.", facts.Status, facts.Total, facts.Subtotal, facts.DeliveryFee, facts.PaymentStatus)
	}

	if intent == IntentWhyLate {
		if delay.IsLate && delay.PrimaryReason != nil {
			ev := ""
			for _, r := range delay.Reasons {
				if r.Code == *delay.PrimaryReason {
					ev = r.Evidence
					break
				}
			}
			if ev != "" {
				return fmt.Sprintf("Your order is %s and about %d min behind the promised time. Main reason: %s (%s).", facts.Status, delay.MinutesLate, humanReason(*delay.PrimaryReason), ev)
			}
			return fmt.Sprintf("Your order is %s and about %d min behind the promised time. Main reason: %s.", facts.Status, delay.MinutesLate, humanReason(*delay.PrimaryReason))
		}
		if etaTime != "" {
			return fmt.Sprintf("Your order isn't late — it is %s and on track to arrive by %s (about %d min).", facts.Status, etaTime, etaMin)
		}
		return fmt.Sprintf("Your order isn't late — its current status is %s.", facts.Status)
	}

	switch facts.Status {
	case orders.StatusPlaced:
		return "Your order is PLACED and waiting for payment confirmation."
	case orders.StatusAccepted:
		if etaTime != "" {
			return fmt.Sprintf("Your order is ACCEPTED and the restaurant is preparing it. Estimated arrival is in about %d min (around %s).", etaMin, etaTime)
		}
		return "Your order is ACCEPTED and the restaurant is preparing it."
	case orders.StatusReady:
		if facts.Rider.Assigned {
			return fmt.Sprintf("Your order is READY and a rider is assigned to pick it up. Estimated arrival is in about %d min.", etaMin)
		}
		return fmt.Sprintf("Your order is READY at the restaurant. We are assigning the nearest rider now (%d offers sent so far).", facts.OffersSent)
	case orders.StatusPickedUp:
		if facts.Rider.DistanceM > 0 && etaTime != "" {
			return fmt.Sprintf("Your order is PICKED_UP — your rider is %.1f km away and should reach you in about %d min (around %s).", float64(facts.Rider.DistanceM)/1000.0, etaMin, etaTime)
		}
		return fmt.Sprintf("Your order is PICKED_UP and on the way to you (estimated %d min).", etaMin)
	case orders.StatusDelivered:
		return "Your order is DELIVERED. Enjoy your meal!"
	case orders.StatusCancelled:
		return "Your order is CANCELLED."
	default:
		return fmt.Sprintf("Your order status is %s.", facts.Status)
	}
}

func humanReason(code string) string {
	switch code {
	case delays.CodePaymentDelay:
		return "payment confirmation delay"
	case delays.CodeRestaurantPrepDelay:
		return "restaurant preparation delay"
	case delays.CodeDispatchDelay:
		return "rider assignment delay"
	case delays.CodeRiderPickupDelay:
		return "rider pickup delay"
	case delays.CodeDeliveryDelay:
		return "delivery transit delay"
	default:
		return code
	}
}
