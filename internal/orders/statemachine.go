package orders

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/httpapi"
)

// Public order statuses — exactly the 6 values from the brief.
const (
	StatusPlaced    = "PLACED"
	StatusAccepted  = "ACCEPTED"
	StatusReady     = "READY"
	StatusPickedUp  = "PICKED_UP"
	StatusDelivered = "DELIVERED"
	StatusCancelled = "CANCELLED"
)

// Payment statuses.
const (
	PayPending       = "PENDING"
	PayPaid          = "PAID"
	PayFailed        = "FAILED"
	PayRefundPending = "REFUND_PENDING"
)

// Dispatch statuses.
const (
	DispatchNotStarted = "NOT_STARTED"
	DispatchSearching  = "SEARCHING"
	DispatchOffered    = "OFFERED"
	DispatchAssigned   = "ASSIGNED"
)

// ActorKind differentiates system callers from role-based JWT callers.
type ActorKind string

const (
	ActorCustomer       ActorKind = "CUSTOMER"
	ActorRestaurant     ActorKind = "RESTAURANT"
	ActorRider          ActorKind = "RIDER"
	ActorAdmin          ActorKind = "ADMIN"
	ActorSystemPayments ActorKind = "system:payments"
	ActorSystemSweeper  ActorKind = "system"
)

// OrderState is the minimal row snapshot evaluated by the state machine.
type OrderState struct {
	Status        string
	PaymentStatus string
	CustomerID    uuid.UUID
	RestaurantID  uuid.UUID
	RiderID       *uuid.UUID
}

// Actor describes who is attempting a transition.
type Actor struct {
	Kind ActorKind
	ID   *uuid.UUID
}

// Rule specifies who may trigger a transition and whether it is an idempotent no-op.
type Rule struct {
	AllowedActors []ActorKind
	NoOp          bool
}

// TransitionTable is the single source of truth for all public order transitions.
var TransitionTable = map[string]map[string]Rule{
	StatusPlaced: {
		StatusAccepted: {
			AllowedActors: []ActorKind{ActorSystemPayments, ActorRestaurant, ActorAdmin},
		},
		StatusCancelled: {
			AllowedActors: []ActorKind{ActorCustomer, ActorRestaurant, ActorAdmin, ActorSystemSweeper},
		},
	},
	StatusAccepted: {
		StatusAccepted: {
			AllowedActors: []ActorKind{ActorRestaurant},
			NoOp:          true,
		},
		StatusReady: {
			AllowedActors: []ActorKind{ActorRestaurant, ActorAdmin},
		},
		StatusCancelled: {
			AllowedActors: []ActorKind{ActorCustomer, ActorRestaurant, ActorAdmin},
		},
	},
	StatusReady: {
		StatusPickedUp: {
			AllowedActors: []ActorKind{ActorRider, ActorAdmin},
		},
		StatusCancelled: {
			AllowedActors: []ActorKind{ActorRestaurant, ActorAdmin},
		},
	},
	StatusPickedUp: {
		StatusDelivered: {
			AllowedActors: []ActorKind{ActorRider, ActorAdmin},
		},
		StatusCancelled: {
			AllowedActors: []ActorKind{ActorAdmin},
		},
	},
	StatusDelivered: {},
	StatusCancelled: {},
}

// rolesEverAllowedToSet encodes role-level authorization independent of current status,
// so error precedence (401 -> 403 -> 409 transition -> 409 guard) is always consistent.
var rolesEverAllowedToSet = map[string]map[ActorKind]bool{
	StatusAccepted: {
		ActorSystemPayments: true,
		ActorRestaurant:     true,
		ActorAdmin:          true,
	},
	StatusReady: {
		ActorRestaurant: true,
		ActorAdmin:      true,
	},
	StatusPickedUp: {
		ActorRider: true,
		ActorAdmin: true,
	},
	StatusDelivered: {
		ActorRider: true,
		ActorAdmin: true,
	},
	StatusCancelled: {
		ActorCustomer:      true,
		ActorRestaurant:    true,
		ActorAdmin:         true,
		ActorSystemSweeper: true,
	},
}

// NormalizeStatus canonicalizes case and maps CANCELED -> CANCELLED.
func NormalizeStatus(s string) (string, bool) {
	u := strings.ToUpper(strings.TrimSpace(s))
	if u == "CANCELED" {
		u = StatusCancelled
	}
	switch u {
	case StatusPlaced, StatusAccepted, StatusReady, StatusPickedUp, StatusDelivered, StatusCancelled:
		return u, true
	default:
		return u, false
	}
}

// AllowedNext returns the list of valid target statuses from `from` (excluding no-ops).
func AllowedNext(from string) []string {
	targets := TransitionTable[from]
	out := make([]string, 0, len(targets))
	for to, rule := range targets {
		if !rule.NoOp {
			out = append(out, to)
		}
	}
	return out
}

// ValidateTransition enforces the fixed error precedence:
// 1. 403 if the actor role may never set `to` or does not own the order
// 2. 409 INVALID_TRANSITION if `from -> to` is not in the transition table
// 3. 409/403 guard failures (PAYMENT_REQUIRED, NOT_ASSIGNED_RIDER)
// Returns (isNoOp, apiErr).
func ValidateTransition(state OrderState, to string, actor Actor) (bool, *httpapi.APIError) {
	// 1. Role may never set target status.
	allowedRoles := rolesEverAllowedToSet[to]
	if !allowedRoles[actor.Kind] {
		return false, httpapi.ErrForbidden(
			httpapi.CodeForbidden,
			fmt.Sprintf("Role %s is not permitted to set order status to %s", actor.Kind, to),
		)
	}

	// 2. Ownership checks for non-admin/non-system callers.
	if err := checkOwnershipForTransition(state, to, actor); err != nil {
		return false, err
	}

	// 3. Transition legality check.
	targets := TransitionTable[state.Status]
	rule, ok := targets[to]
	if !ok {
		return false, httpapi.ErrConflict(
			httpapi.CodeInvalidTransition,
			fmt.Sprintf("Cannot move order from %s to %s", state.Status, to),
			map[string]any{
				"from":    state.Status,
				"to":      to,
				"allowed": AllowedNext(state.Status),
			},
		)
	}

	// Actor allowed for this specific from->to pair?
	actorAllowed := false
	for _, a := range rule.AllowedActors {
		if a == actor.Kind {
			actorAllowed = true
			break
		}
	}
	if !actorAllowed {
		return false, httpapi.ErrForbidden(
			httpapi.CodeForbidden,
			fmt.Sprintf("Role %s cannot transition order from %s to %s", actor.Kind, state.Status, to),
		)
	}

	// 4. Guards.
	if state.Status == StatusPlaced && to == StatusAccepted && state.PaymentStatus != PayPaid {
		return false, httpapi.ErrConflict(
			httpapi.CodePaymentRequired,
			"Order cannot be accepted before payment succeeds",
			map[string]any{"payment_status": state.PaymentStatus},
		)
	}

	if (to == StatusPickedUp || to == StatusDelivered) && actor.Kind == ActorRider {
		if state.RiderID == nil || actor.ID == nil || *state.RiderID != *actor.ID {
			return false, httpapi.ErrForbidden(
				httpapi.CodeNotAssignedRider,
				"Only the assigned rider can perform this action",
			)
		}
	}

	return rule.NoOp, nil
}

func checkOwnershipForTransition(state OrderState, to string, actor Actor) *httpapi.APIError {
	switch actor.Kind {
	case ActorAdmin, ActorSystemPayments, ActorSystemSweeper:
		return nil
	case ActorCustomer:
		if actor.ID == nil || state.CustomerID != *actor.ID {
			return httpapi.ErrForbidden(httpapi.CodeForbidden, "You do not own this order")
		}
		return nil
	case ActorRestaurant:
		if actor.ID == nil || state.RestaurantID != *actor.ID {
			return httpapi.ErrForbidden(httpapi.CodeForbidden, "This order belongs to a different restaurant")
		}
		return nil
	case ActorRider:
		if to == StatusPickedUp || to == StatusDelivered {
			if state.RiderID == nil || actor.ID == nil || *state.RiderID != *actor.ID {
				return httpapi.ErrForbidden(httpapi.CodeNotAssignedRider, "Only the assigned rider can perform this action")
			}
		}
		return nil
	default:
		return httpapi.ErrForbidden(httpapi.CodeForbidden, "Unknown actor role")
	}
}

// ActorFromPrincipal converts a verified JWT Principal into a state-machine Actor.
func ActorFromPrincipal(p auth.Principal) Actor {
	id := p.UserID
	return Actor{
		Kind: ActorKind(p.Role),
		ID:   &id,
	}
}

// IsTerminal reports whether an order status can never transition further.
func IsTerminal(status string) bool {
	return status == StatusDelivered || status == StatusCancelled
}
