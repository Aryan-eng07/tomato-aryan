package jobs

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// Queue names used across api and worker processes.
const (
	QueueDispatch    = "dispatch"
	QueueMaintenance = "maintenance"
	QueuePayments    = "payments"
)

// Enqueuer abstracts transactional and non-transactional job insertion so
// the underlying broker (River on Postgres) remains replaceable.
type Enqueuer interface {
	InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) error
	Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) error
}

// RiverEnqueuer adapts *river.Client[pgx.Tx] to Enqueuer.
type RiverEnqueuer struct {
	Client *river.Client[pgx.Tx]
}

func (r *RiverEnqueuer) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) error {
	_, err := r.Client.InsertTx(ctx, tx, args, opts)
	return err
}

func (r *RiverEnqueuer) Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) error {
	_, err := r.Client.Insert(ctx, args, opts)
	return err
}

// NoopEnqueuer is used in isolated unit tests that do not spin up River.
type NoopEnqueuer struct{}

func (NoopEnqueuer) InsertTx(context.Context, pgx.Tx, river.JobArgs, *river.InsertOpts) error {
	return nil
}

func (NoopEnqueuer) Insert(context.Context, river.JobArgs, *river.InsertOpts) error {
	return nil
}

// --- Job argument definitions ---

// DispatchOrderArgs queues candidate lookup and offer creation for a READY order.
type DispatchOrderArgs struct {
	OrderID uuid.UUID `json:"order_id"`
	Round   int       `json:"round"`
}

func (DispatchOrderArgs) Kind() string { return "dispatch_order" }

func (DispatchOrderArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueDispatch,
		MaxAttempts: 5,
		UniqueOpts: river.UniqueOpts{
			ByArgs:   true,
			ByPeriod: 5 * time.Second,
		},
	}
}

// ExpireOfferArgs fires at offer.expires_at to clean up unanswered offers.
type ExpireOfferArgs struct {
	OfferID uuid.UUID `json:"offer_id"`
}

func (ExpireOfferArgs) Kind() string { return "expire_offer" }

func (ExpireOfferArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueDispatch,
		MaxAttempts: 5,
	}
}

// RiderAvailableArgs triggers event-driven re-dispatch when a rider frees up.
type RiderAvailableArgs struct {
	RiderID uuid.UUID `json:"rider_id"`
}

func (RiderAvailableArgs) Kind() string { return "rider_available" }

func (RiderAvailableArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueDispatch,
		MaxAttempts: 3,
		UniqueOpts: river.UniqueOpts{
			ByArgs:   true,
			ByPeriod: 2 * time.Second,
		},
	}
}

// RiderPresenceChangedArgs persists ONLINE/OFFLINE transitions to Postgres asynchronously.
type RiderPresenceChangedArgs struct {
	RiderID   uuid.UUID `json:"rider_id"`
	Presence  string    `json:"presence"` // ONLINE | OFFLINE
	ChangedAt time.Time `json:"changed_at"`
}

func (RiderPresenceChangedArgs) Kind() string { return "rider_presence_changed" }

func (RiderPresenceChangedArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueMaintenance,
		MaxAttempts: 5,
	}
}

// MockWebhookArgs sends a real signed HTTP webhook from the mock payment provider.
type MockWebhookArgs struct {
	OrderID     uuid.UUID `json:"order_id"`
	AmountPaise int64     `json:"amount_paise"`
	EventType   string    `json:"event_type"` // payment.succeeded | payment.failed
}

func (MockWebhookArgs) Kind() string { return "mock_payment_webhook" }

func (MockWebhookArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueuePayments,
		MaxAttempts: 3,
	}
}

// --- Periodic job args ---

type PresenceSweepArgs struct{}

func (PresenceSweepArgs) Kind() string { return "presence_sweep" }

type OfferSweepArgs struct{}

func (OfferSweepArgs) Kind() string { return "offer_sweep" }

type ReconcileArgs struct{}

func (ReconcileArgs) Kind() string { return "reconcile" }

type DelayClassifyArgs struct{}

func (DelayClassifyArgs) Kind() string { return "delay_classify" }

type SurgeComputeArgs struct{}

func (SurgeComputeArgs) Kind() string { return "surge_compute" }

type CleanupIdempotencyArgs struct{}

func (CleanupIdempotencyArgs) Kind() string { return "cleanup_idempotency" }

type UnpaidOrderSweepArgs struct{}

func (UnpaidOrderSweepArgs) Kind() string { return "unpaid_order_sweep" }
