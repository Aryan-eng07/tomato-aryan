package orders

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/httpapi"
)

func TestValidateTransition_AllPairsAndGuards(t *testing.T) {
	custID := uuid.New()
	otherCustID := uuid.New()
	restID := uuid.New()
	riderID := uuid.New()
	otherRiderID := uuid.New()

	base := func(status, pay string, assigned *uuid.UUID) OrderState {
		return OrderState{
			Status:        status,
			PaymentStatus: pay,
			CustomerID:    custID,
			RestaurantID:  restID,
			RiderID:       assigned,
		}
	}

	cases := []struct {
		name      string
		state     OrderState
		to        string
		actor     Actor
		wantNoOp  bool
		wantStat  int
		wantCode  string
	}{
		{"placed->accepted unpaid restaurant", base(StatusPlaced, PayPending, nil), StatusAccepted, Actor{Kind: ActorRestaurant, ID: &restID}, false, http.StatusConflict, httpapi.CodePaymentRequired},
		{"placed->accepted paid restaurant", base(StatusPlaced, PayPaid, nil), StatusAccepted, Actor{Kind: ActorRestaurant, ID: &restID}, false, 0, ""},
		{"placed->accepted paid system:payments", base(StatusPlaced, PayPaid, nil), StatusAccepted, Actor{Kind: ActorSystemPayments}, false, 0, ""},
		{"accepted->accepted noop restaurant", base(StatusAccepted, PayPaid, nil), StatusAccepted, Actor{Kind: ActorRestaurant, ID: &restID}, true, 0, ""},
		{"placed->ready illegal", base(StatusPlaced, PayPaid, nil), StatusReady, Actor{Kind: ActorRestaurant, ID: &restID}, false, http.StatusConflict, httpapi.CodeInvalidTransition},
		{"accepted->ready restaurant", base(StatusAccepted, PayPaid, nil), StatusReady, Actor{Kind: ActorRestaurant, ID: &restID}, false, 0, ""},
		{"accepted->ready wrong role customer", base(StatusAccepted, PayPaid, nil), StatusReady, Actor{Kind: ActorCustomer, ID: &custID}, false, http.StatusForbidden, httpapi.CodeForbidden},
		{"ready->picked_up unassigned rider", base(StatusReady, PayPaid, nil), StatusPickedUp, Actor{Kind: ActorRider, ID: &riderID}, false, http.StatusForbidden, httpapi.CodeNotAssignedRider},
		{"ready->picked_up wrong rider", base(StatusReady, PayPaid, &riderID), StatusPickedUp, Actor{Kind: ActorRider, ID: &otherRiderID}, false, http.StatusForbidden, httpapi.CodeNotAssignedRider},
		{"ready->picked_up assigned rider", base(StatusReady, PayPaid, &riderID), StatusPickedUp, Actor{Kind: ActorRider, ID: &riderID}, false, 0, ""},
		{"picked_up->delivered assigned rider", base(StatusPickedUp, PayPaid, &riderID), StatusDelivered, Actor{Kind: ActorRider, ID: &riderID}, false, 0, ""},
		{"picked_up->cancelled customer forbidden", base(StatusPickedUp, PayPaid, &riderID), StatusCancelled, Actor{Kind: ActorCustomer, ID: &custID}, false, http.StatusForbidden, httpapi.CodeForbidden},
		{"picked_up->cancelled admin allowed", base(StatusPickedUp, PayPaid, &riderID), StatusCancelled, Actor{Kind: ActorAdmin}, false, 0, ""},
		{"delivered->cancelled illegal", base(StatusDelivered, PayPaid, &riderID), StatusCancelled, Actor{Kind: ActorAdmin}, false, http.StatusConflict, httpapi.CodeInvalidTransition},
		{"other customer cancel forbidden", base(StatusPlaced, PayPending, nil), StatusCancelled, Actor{Kind: ActorCustomer, ID: &otherCustID}, false, http.StatusForbidden, httpapi.CodeForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			noop, apiErr := ValidateTransition(tc.state, tc.to, tc.actor)
			if tc.wantStat == 0 {
				if apiErr != nil {
					t.Fatalf("unexpected error: %v", apiErr)
				}
				if noop != tc.wantNoOp {
					t.Fatalf("got noop=%v want %v", noop, tc.wantNoOp)
				}
				return
			}
			if apiErr == nil {
				t.Fatalf("expected error %d/%s, got nil", tc.wantStat, tc.wantCode)
			}
			if apiErr.GetStatus() != tc.wantStat || apiErr.Err.Code != tc.wantCode {
				t.Fatalf("got %d/%s want %d/%s", apiErr.GetStatus(), apiErr.Err.Code, tc.wantStat, tc.wantCode)
			}
		})
	}
}

func TestNormalizeStatus(t *testing.T) {
	if s, ok := NormalizeStatus("canceled"); !ok || s != StatusCancelled {
		t.Fatalf("expected CANCELED to normalize to CANCELLED, got %q %v", s, ok)
	}
	if s, ok := NormalizeStatus("  ready "); !ok || s != StatusReady {
		t.Fatalf("expected ready -> READY, got %q %v", s, ok)
	}
	if _, ok := NormalizeStatus("ASSIGNED"); ok {
		t.Fatalf("ASSIGNED must not be a valid public order status")
	}
}

func TestParseLenientCreateRequest_AliasesAndFingerprint(t *testing.T) {
	restID := uuid.NewString()
	rawA := []byte(`{"restaurantId":"` + restID + `","items":[{"name":"Dosa","qty":2,"unit_price":120}],"delivery_location":{"latitude":12.98,"lon":77.60},"extra_ignored":true}`)
	rawB := []byte(`{"restaurant_id":"` + restID + `","dropoff":{"lat":12.98,"lng":77.60},"items":[{"price":120,"quantity":2,"name":"Dosa"}]}`)

	a, errA := ParseLenientCreateRequest(rawA)
	b, errB := ParseLenientCreateRequest(rawB)
	if errA != nil || errB != nil {
		t.Fatalf("unexpected parse errors: %v / %v", errA, errB)
	}
	fa, _ := a.Fingerprint()
	fb, _ := b.Fingerprint()
	if !bytes.Equal(fa, fb) {
		t.Fatalf("equivalent aliased requests should produce identical fingerprints")
	}
}
