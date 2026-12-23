//go:build integration

package race

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/dispatch"
	"github.com/tomato-live/tomato/internal/ops"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/payments"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/db"
	"github.com/tomato-live/tomato/internal/platform/geo"
	"github.com/tomato-live/tomato/internal/platform/jobs"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
	"github.com/tomato-live/tomato/internal/riders"
)

func setupEnv(t *testing.T) (context.Context, config.Config, *pgxpool.Pool, *goredis.Client, *orders.Service, *dispatch.Service, *riders.LocationService, *payments.Service) {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	redisURL := os.Getenv("REDIS_URL")
	if dbURL == "" || redisURL == "" {
		t.Skip("set DATABASE_URL and REDIS_URL to run integration/race tests")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.RunMigrations(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	rdb, err := rds.Connect(ctx, redisURL)
	if err != nil {
		t.Fatalf("connect redis: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	_ = rdb.FlushDB(ctx).Err()

	cfg := config.Config{
		PaymentWebhookSecret:   "whsec_aiopen_r2_test",
		WebhookTolerance:       300 * time.Second,
		WebhookDuplicateStatus: 200,
		AutoAcceptOnPayment:    true,
		EvalDefaultItemPaise:   15000,
		OfferTTL:               30 * time.Second,
		RiderOfflineAfter:      60 * time.Second,
		RiderReleaseAfter:      180 * time.Second,
		DispatchRadiiKM:        []float64{5, 8, 12},
		DispatchExcludeWindow:  300 * time.Second,
		DispatchConcurrency:    16,
		BatchingEnabled:        true,
		SurgeEnabled:           false,
	}
	clk := clock.RealClock{}
	orderSvc := orders.NewService(cfg, pool, jobs.NoopEnqueuer{}, clk)
	surgeSvc := dispatch.NewSurgeService(cfg, pool, rdb, clk)
	dispatchSvc := dispatch.NewService(cfg, pool, rdb, jobs.NoopEnqueuer{}, orderSvc, surgeSvc, clk, nil, nil)
	locSvc := riders.NewLocationService(rdb, jobs.NoopEnqueuer{}, clk, nil, nil)
	paySvc := payments.NewService(cfg, pool, clk, nil, nil)
	return ctx, cfg, pool, rdb, orderSvc, dispatchSvc, locSvc, paySvc
}

func assertInvariants(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	rep, err := ops.CheckInvariants(ctx, pool, nil)
	if err != nil {
		t.Fatalf("check invariants: %v", err)
	}
	if !rep.OK {
		t.Fatalf("invariant violation detected: %+v", rep.Violations)
	}
}

func seedActors(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (custID, restID, riderID uuid.UUID) {
	t.Helper()
	custID, restID, riderID = uuid.New(), uuid.New(), uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO users (id, role, display_name) VALUES ($1,'CUSTOMER','C'),($2,'RESTAURANT','R'),($3,'RIDER','D')`, custID, restID, riderID)
	if err != nil {
		t.Fatalf("insert users: %v", err)
	}
	_, _ = pool.Exec(ctx, `INSERT INTO customers (id, default_lat, default_lng) VALUES ($1, 12.985, 77.605)`, custID)
	_, _ = pool.Exec(ctx, `INSERT INTO restaurants (id, lat, lng, prep_estimate_s) VALUES ($1, 12.9716, 77.5946, 600)`, restID)
	_, _ = pool.Exec(ctx, `INSERT INTO riders (id, capacity, active_load, presence) VALUES ($1, 2, 0, 'ONLINE')`, riderID)
	return custID, restID, riderID
}

// G1 Test 1: 50 concurrent dispatches for the same READY order -> exactly 1 PENDING offer.
func TestDispatch_SameOrderFiftyWorkers(t *testing.T) {
	ctx, _, pool, _, orderSvc, dispatchSvc, locSvc, _ := setupEnv(t)
	custID, restID, riderID := seedActors(t, ctx, pool)
	_, _ = locSvc.Ingest(ctx, riderID, riders.LocationPayload{Lat: 12.9718, Lng: 77.5948})

	orderID := createReadyOrder(t, ctx, pool, orderSvc, custID, restID)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = dispatchSvc.DispatchOrder(ctx, orderID, 0)
		}()
	}
	close(start)
	wg.Wait()

	var pending int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM dispatch_offers WHERE order_id = $1 AND status = 'PENDING'`, orderID).Scan(&pending)
	if pending != 1 {
		t.Fatalf("expected exactly 1 pending offer, got %d", pending)
	}
	assertInvariants(t, ctx, pool)
}

// G1 Test 3: 50 concurrent accepts of the same offer -> load +1 once, all succeed (idempotent replay).
func TestAccept_SameOfferFiftyTimes(t *testing.T) {
	ctx, _, pool, _, orderSvc, dispatchSvc, locSvc, _ := setupEnv(t)
	custID, restID, riderID := seedActors(t, ctx, pool)
	_, _ = locSvc.Ingest(ctx, riderID, riders.LocationPayload{Lat: 12.9718, Lng: 77.5948})

	orderID := createReadyOrder(t, ctx, pool, orderSvc, custID, restID)
	_, _ = dispatchSvc.DispatchOrder(ctx, orderID, 0)
	offers, _ := dispatchSvc.ListRiderOffers(ctx, riderID)
	if len(offers) != 1 {
		t.Fatalf("expected 1 offer")
	}
	offerID, _ := uuid.Parse(offers[0].OfferID)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var okCount int64
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := dispatchSvc.AcceptOffer(ctx, riderID, offerID); err == nil {
				atomic.AddInt64(&okCount, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	var load int
	_ = pool.QueryRow(ctx, `SELECT active_load FROM riders WHERE id = $1`, riderID).Scan(&load)
	if load != 1 {
		t.Fatalf("expected active_load=1, got %d", load)
	}
	if okCount != 50 {
		t.Fatalf("expected idempotent 200 for all 50 accepts, got %d", okCount)
	}
	assertInvariants(t, ctx, pool)
}

// G1 Test 9: 50 parallel order creates with same Idempotency-Key -> 1 order row.
func TestCreateOrder_SameKeyFiftyParallel(t *testing.T) {
	ctx, _, pool, _, orderSvc, _, _, _ := setupEnv(t)
	custID, restID, _ := seedActors(t, ctx, pool)
	p := auth.Principal{UserID: custID, Role: auth.RoleCustomer}
	req := orders.NormalizedCreateRequest{
		RestaurantID: restID,
		Items:        []orders.NormalizedItem{{Name: "Dosa", Quantity: 1}},
		Dropoff:      &geo.Point{Lat: 12.985, Lng: 77.605},
	}
	key := "race-" + uuid.NewString()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = orderSvc.CreateOrder(ctx, p, key, req)
		}()
	}
	close(start)
	wg.Wait()

	var count int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM orders WHERE customer_id = $1 AND idempotency_key = $2`, custID, key).Scan(&count)
	if count != 1 {
		t.Fatalf("expected 1 order row, got %d", count)
	}
	assertInvariants(t, ctx, pool)
}

func createReadyOrder(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orderSvc *orders.Service, custID, restID uuid.UUID) uuid.UUID {
	t.Helper()
	oid := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO orders (
			id, customer_id, restaurant_id, status, payment_status, dispatch_status,
			subtotal_paise, total_paise, dropoff_lat, dropoff_lng, prep_estimate_s,
			promised_delivery_at, idempotency_key, paid_at, accepted_at, ready_at
		) VALUES (
			$1, $2, $3, 'READY', 'PAID', 'SEARCHING',
			15000, 15000, 12.985, 77.605, 600,
			now() + interval '30 minutes', $4, now(), now(), now()
		)
	`, oid, custID, restID, "seed-"+oid.String())
	if err != nil {
		t.Fatalf("insert ready order: %v", err)
	}
	_ = orderSvc
	return oid
}
