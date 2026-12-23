package dispatch

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/tomato-live/tomato/internal/platform/jobs"
)

// DispatchOrderWorker executes candidate search and offer creation.
type DispatchOrderWorker struct {
	river.WorkerDefaults[jobs.DispatchOrderArgs]
	svc *Service
}

func NewDispatchOrderWorker(svc *Service) *DispatchOrderWorker {
	return &DispatchOrderWorker{svc: svc}
}

func (w *DispatchOrderWorker) Work(ctx context.Context, job *river.Job[jobs.DispatchOrderArgs]) error {
	snooze, err := w.svc.DispatchOrder(ctx, job.Args.OrderID, job.Args.Round)
	if err != nil {
		return err
	}
	if snooze > 0 {
		return river.JobSnooze(snooze)
	}
	return nil
}

// ExpireOfferWorker fires at offer.expires_at to clean up unanswered offers.
type ExpireOfferWorker struct {
	river.WorkerDefaults[jobs.ExpireOfferArgs]
	svc *Service
}

func NewExpireOfferWorker(svc *Service) *ExpireOfferWorker {
	return &ExpireOfferWorker{svc: svc}
}

func (w *ExpireOfferWorker) Work(ctx context.Context, job *river.Job[jobs.ExpireOfferArgs]) error {
	_, err := w.svc.ExpireOffer(ctx, job.Args.OfferID)
	return err
}

// RiderAvailableWorker wakes nearby waiting READY orders when a rider becomes available.
type RiderAvailableWorker struct {
	river.WorkerDefaults[jobs.RiderAvailableArgs]
	svc *Service
}

func NewRiderAvailableWorker(svc *Service) *RiderAvailableWorker {
	return &RiderAvailableWorker{svc: svc}
}

func (w *RiderAvailableWorker) Work(ctx context.Context, job *river.Job[jobs.RiderAvailableArgs]) error {
	return w.svc.OnRiderAvailable(ctx, job.Args.RiderID)
}

// OfferSweepWorker periodically cleans up any expired offer missed by its timer job.
type OfferSweepWorker struct {
	river.WorkerDefaults[jobs.OfferSweepArgs]
	svc *Service
}

func NewOfferSweepWorker(svc *Service) *OfferSweepWorker {
	return &OfferSweepWorker{svc: svc}
}

func (w *OfferSweepWorker) Work(ctx context.Context, _ *river.Job[jobs.OfferSweepArgs]) error {
	_, err := w.svc.SweepExpiredOffers(ctx)
	return err
}

// ReconcileWorker periodically re-queues stuck READY orders and rebuilds Redis copy sets.
type ReconcileWorker struct {
	river.WorkerDefaults[jobs.ReconcileArgs]
	svc *Service
}

func NewReconcileWorker(svc *Service) *ReconcileWorker {
	return &ReconcileWorker{svc: svc}
}

func (w *ReconcileWorker) Work(ctx context.Context, _ *river.Job[jobs.ReconcileArgs]) error {
	return w.svc.Reconcile(ctx)
}

// CleanupIdempotencyWorker deletes idempotency_keys older than 24 hours.
type CleanupIdempotencyWorker struct {
	river.WorkerDefaults[jobs.CleanupIdempotencyArgs]
	pool *pgxpool.Pool
}

func NewCleanupIdempotencyWorker(pool *pgxpool.Pool) *CleanupIdempotencyWorker {
	return &CleanupIdempotencyWorker{pool: pool}
}

func (w *CleanupIdempotencyWorker) Work(ctx context.Context, _ *river.Job[jobs.CleanupIdempotencyArgs]) error {
	_, err := w.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE created_at < now() - interval '24 hours'`)
	return err
}

// UnpaidOrderSweepWorker cancels PLACED orders unpaid for more than 15 minutes.
type UnpaidOrderSweepWorker struct {
	river.WorkerDefaults[jobs.UnpaidOrderSweepArgs]
	pool *pgxpool.Pool
}

func NewUnpaidOrderSweepWorker(pool *pgxpool.Pool) *UnpaidOrderSweepWorker {
	return &UnpaidOrderSweepWorker{pool: pool}
}

func (w *UnpaidOrderSweepWorker) Work(ctx context.Context, _ *river.Job[jobs.UnpaidOrderSweepArgs]) error {
	_, err := w.pool.Exec(ctx, `
		WITH expired AS (
			UPDATE orders
			SET status = 'CANCELLED', cancel_reason = 'PAYMENT_TIMEOUT',
				cancelled_at = now(), updated_at = now(), version = version + 1
			WHERE status = 'PLACED' AND payment_status = 'PENDING'
				AND created_at < now() - interval '15 minutes'
			RETURNING id
		)
		INSERT INTO order_events (order_id, kind, from_status, to_status, actor_role, data)
		SELECT id, 'STATUS_CHANGED', 'PLACED', 'CANCELLED', 'system', '{"reason":"PAYMENT_TIMEOUT"}'::jsonb
		FROM expired
	`)
	return err
}
