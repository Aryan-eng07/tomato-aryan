package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/tomato-live/tomato/internal/auth"
	"github.com/tomato-live/tomato/internal/delays"
	"github.com/tomato-live/tomato/internal/dispatch"
	"github.com/tomato-live/tomato/internal/eval"
	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/ops"
	"github.com/tomato-live/tomato/internal/orders"
	"github.com/tomato-live/tomato/internal/payments"
	"github.com/tomato-live/tomato/internal/platform/clock"
	"github.com/tomato-live/tomato/internal/platform/config"
	"github.com/tomato-live/tomato/internal/platform/db"
	"github.com/tomato-live/tomato/internal/platform/jobs"
	"github.com/tomato-live/tomato/internal/platform/logging"
	"github.com/tomato-live/tomato/internal/platform/metrics"
	rds "github.com/tomato-live/tomato/internal/platform/redis"
	"github.com/tomato-live/tomato/internal/riders"
	"github.com/tomato-live/tomato/internal/support"
	"github.com/tomato-live/tomato/internal/tracking"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}
	log := logging.New(cfg.LogLevel)

	mode := cfg.ProcessMode
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		mode = strings.ToLower(strings.TrimSpace(os.Args[1]))
	}

	switch mode {
	case "migrate":
		if err := runMigrate(cfg, log); err != nil {
			log.Error("migrate failed", "error", err.Error())
			os.Exit(1)
		}
	case "seed":
		if err := runSeed(cfg, log); err != nil {
			log.Error("seed failed", "error", err.Error())
			os.Exit(1)
		}
	case "sign-webhook":
		if err := runSignWebhook(cfg, os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "sign-webhook error: %v\n", err)
			os.Exit(1)
		}
	case "api", "worker", "all":
		if err := runServer(mode, cfg, log); err != nil {
			log.Error("server exited with error", "mode", mode, "error", err.Error())
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "usage: tomato [api|worker|all|migrate|seed|sign-webhook]\n")
		os.Exit(2)
	}
}

func runMigrate(cfg config.Config, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := db.RunMigrations(ctx, pool); err != nil {
		return err
	}
	if err := auth.SeedAdmin(ctx, pool, cfg.AdminEmail, cfg.AdminPassword); err != nil {
		return fmt.Errorf("seed admin: %w", err)
	}
	log.Info("migrations and admin seed complete")
	return nil
}

func runSeed(cfg config.Config, log *slog.Logger) error {
	if err := runMigrate(cfg, log); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Seed one demo restaurant with menu items if none exist yet.
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM restaurants`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		log.Info("demo seed skipped; restaurants already exist", "count", count)
		return nil
	}

	hash, err := auth.HashPassword("demo-password")
	if err != nil {
		return err
	}
	return db.InTx(ctx, pool, func(tx *db.Tx) error {
		var restID, custID, riderID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO users (role, email, password_hash, display_name)
			VALUES ('RESTAURANT', 'kitchen@tomato.local', $1, 'Indiranagar Tiffin House')
			RETURNING id::text
		`, hash).Scan(&restID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO restaurants (id, lat, lng, prep_estimate_s)
			VALUES ($1::uuid, 12.9716, 77.5946, 600)
		`, restID); err != nil {
			return err
		}
		items := []struct {
			name  string
			paise int64
		}{
			{"Masala Dosa", 12000},
			{"Paneer Wrap", 15950},
			{"Filter Coffee", 5500},
		}
		for _, it := range items {
			if _, err := tx.Exec(ctx, `
				INSERT INTO menu_items (restaurant_id, name, price_paise, available)
				VALUES ($1::uuid, $2, $3, true)
			`, restID, it.name, it.paise); err != nil {
				return err
			}
		}

		if err := tx.QueryRow(ctx, `
			INSERT INTO users (role, email, password_hash, display_name)
			VALUES ('CUSTOMER', 'customer@tomato.local', $1, 'Demo Customer')
			RETURNING id::text
		`, hash).Scan(&custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO customers (id, default_lat, default_lng)
			VALUES ($1::uuid, 12.9850, 77.6050)
		`, custID); err != nil {
			return err
		}

		if err := tx.QueryRow(ctx, `
			INSERT INTO users (role, email, password_hash, display_name)
			VALUES ('RIDER', 'rider@tomato.local', $1, 'Demo Rider')
			RETURNING id::text
		`, hash).Scan(&riderID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO riders (id, capacity, active_load, presence)
			VALUES ($1::uuid, 2, 0, 'OFFLINE')
		`, riderID)
		log.Info("demo seed complete", "restaurant_id", restID, "customer_id", custID, "rider_id", riderID)
		return err
	})
}

func runSignWebhook(cfg config.Config, args []string) error {
	fs := flag.NewFlagSet("sign-webhook", flag.ExitOnError)
	orderID := fs.String("order", "", "Order UUID")
	amount := fs.String("amount", "", "Order total in rupees (e.g. 240.00)")
	eventID := fs.String("event", "evt_manual_001", "Webhook event ID")
	eventType := fs.String("type", "payment.succeeded", "Webhook event type")
	baseURL := fs.String("base-url", cfg.PublicBaseURL, "Target API base URL")
	secret := fs.String("secret", cfg.PaymentWebhookSecret, "Webhook signing secret")
	_ = fs.Parse(args)

	if *orderID == "" || *amount == "" {
		return errors.New("--order and --amount are required")
	}
	paise, err := httpapi.ParseRupeesToPaise(*amount)
	if err != nil {
		return fmt.Errorf("invalid --amount: %w", err)
	}
	body, err := json.Marshal(map[string]any{
		"id":   *eventID,
		"type": *eventType,
		"data": map[string]any{
			"order_id": *orderID,
			"amount":   httpapi.PaiseToRupees(paise),
		},
	})
	if err != nil {
		return err
	}
	ts := time.Now().UTC().Unix()
	sig := payments.FormatSignatureHeader(*secret, ts, body)
	fmt.Printf("curl -s -X POST %s/api/payments/webhook -H 'Content-Type: application/json' -H 'X-Signature: %s' --data-raw '%s'\n",
		strings.TrimRight(*baseURL, "/"), sig, string(body))
	return nil
}

func runServer(mode string, cfg config.Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	rdb, err := rds.Connect(ctx, cfg.RedisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()

	clk := clock.RealClock{}
	m := metrics.New(nil)
	authSvc := auth.NewService(cfg.JWTSecret, cfg.JWTTTL, auth.ServiceSettings{
		RefreshTTL:     cfg.JWTRefreshTTL,
		CookieSecure:   cfg.AuthCookieSecure,
		CookieSameSite: cfg.AuthCookieSameSite,
		AllowedOrigins: cfg.CORSAllowedOrigins,
	})

	// Wire River client: insert-only in api mode; full worker pool + leader periodic jobs in worker/all.
	enqueuerHolder := &jobs.RiverEnqueuer{}
	etaEng := tracking.NewETAEngine(nil)
	pub := tracking.NewPublisher(pool, rdb, etaEng, clk, log)

	orderSvc := orders.NewService(cfg, pool, enqueuerHolder, clk)
	locSvc := riders.NewLocationService(rdb, enqueuerHolder, clk, m, log)
	surgeSvc := dispatch.NewSurgeService(cfg, pool, rdb, clk)
	dispatchSvc := dispatch.NewService(cfg, pool, rdb, enqueuerHolder, orderSvc, surgeSvc, clk, m, log)
	presenceSweeper := riders.NewPresenceSweeper(cfg, pool, rdb, clk, log)
	delaySvc := delays.NewService(pool, clk)
	paySvc := payments.NewService(cfg, pool, clk, m, log)
	supportSvc := support.NewService(cfg, pool, orderSvc, delaySvc, clk, m, log)

	// Connect decoupled hooks.
	orderSvc.SetPublisher(pub)
	orderSvc.SetSurgeLookup(surgeSvc)
	orderSvc.SetLocationLookup(locSvc)
	orderSvc.SetETALookup(pub)
	paySvc.SetPublisher(pub)
	locSvc.SetTrackingHook(pub)
	dispatchSvc.SetAssignPublisher(pub)
	presenceSweeper.SetOfflineOfferHandler(dispatchSvc)

	riverClient, err := buildRiverClient(mode, cfg, pool, dispatchSvc, presenceSweeper, delaySvc, surgeSvc)
	if err != nil {
		return err
	}
	enqueuerHolder.Client = riverClient

	if mode == "worker" || mode == "all" {
		if err := riverClient.Start(ctx); err != nil {
			return fmt.Errorf("start river worker: %w", err)
		}
		defer func() {
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = riverClient.Stop(stopCtx)
		}()
		log.Info("river worker started", "mode", mode, "dispatch_concurrency", cfg.DispatchConcurrency)
	}

	if mode == "worker" {
		<-ctx.Done()
		log.Info("worker shutting down")
		return nil
	}

	// API / all mode: start SSE hub and HTTP server.
	hub := tracking.NewHub(rdb, m, log, cfg.SSEMaxStreamsPerUser, cfg.SSEMaxStreamsTotal)
	hub.Start()
	defer hub.Stop()

	srv := httpapi.NewServer(log, m, pool, rdb, cfg.CORSAllowedOrigins)
	rl := httpapi.NewRateLimiter(cfg.RateLimitEnabled, rdb, log)

	// Mount auth, eval, orders, payments, riders, tracking, support, ops.
	auth.RegisterRoutes(srv.API, pool, authSvc, rl)
	eval.RegisterRoutes(srv.API, cfg, pool, rdb, authSvc)
	orders.RegisterRoutes(srv.Router, srv.API, orderSvc, authSvc, rl)
	payments.RegisterRoutes(srv.Router, srv.API, cfg, pool, paySvc, enqueuerHolder, rl)
	riders.RegisterRoutes(srv.Router, srv.API, locSvc, dispatchSvc, rdb, authSvc, rl)
	tracking.RegisterRoutes(srv.Router, srv.API, hub, orderSvc, authSvc, clk, m, cfg.SSEKeepalive)
	support.RegisterRoutes(srv.Router, srv.API, supportSvc, authSvc, rl)
	ops.RegisterRoutes(srv.API, pool, authSvc, locSvc, dispatchSvc, surgeSvc, m)

	// Optional static demo UI at /demo/.
	demoDir := filepath.Join(".", "web", "demo")
	if info, err := os.Stat(demoDir); err == nil && info.IsDir() {
		fs := http.FileServer(http.Dir(demoDir))
		srv.Router.Handle("/demo/*", http.StripPrefix("/demo/", fs))
		srv.Router.Get("/demo", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/demo/", http.StatusMovedPermanently)
		})
	}

	httpSrv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.Router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second, // Disabled per-request inside SSE handlers.
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("http server listening", "addr", cfg.HTTPAddr, "mode", mode)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("http server shutting down")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

func buildRiverClient(
	mode string,
	cfg config.Config,
	pool *pgxpool.Pool,
	dispatchSvc *dispatch.Service,
	presenceSweeper *riders.PresenceSweeper,
	delaySvc *delays.Service,
	surgeSvc *dispatch.SurgeService,
) (*river.Client[pgx.Tx], error) {
	riverCfg := &river.Config{
		FetchCooldown:     100 * time.Millisecond,
		FetchPollInterval: 250 * time.Millisecond,
	}

	if mode == "worker" || mode == "all" {
		workers := river.NewWorkers()
		river.AddWorker(workers, dispatch.NewDispatchOrderWorker(dispatchSvc))
		river.AddWorker(workers, dispatch.NewExpireOfferWorker(dispatchSvc))
		river.AddWorker(workers, dispatch.NewRiderAvailableWorker(dispatchSvc))
		river.AddWorker(workers, dispatch.NewOfferSweepWorker(dispatchSvc))
		river.AddWorker(workers, dispatch.NewReconcileWorker(dispatchSvc))
		river.AddWorker(workers, dispatch.NewCleanupIdempotencyWorker(pool))
		river.AddWorker(workers, dispatch.NewUnpaidOrderSweepWorker(pool))
		river.AddWorker(workers, riders.NewPresenceChangedWorker(pool))
		river.AddWorker(workers, riders.NewPresenceSweepWorker(presenceSweeper))
		river.AddWorker(workers, delays.NewDelayClassifyWorker(delaySvc))
		river.AddWorker(workers, dispatch.NewSurgeComputeWorker(surgeSvc))
		river.AddWorker(workers, payments.NewMockWebhookWorker(cfg))

		riverCfg.Workers = workers
		riverCfg.Queues = map[string]river.QueueConfig{
			jobs.QueueDispatch:    {MaxWorkers: cfg.DispatchConcurrency},
			jobs.QueueMaintenance: {MaxWorkers: 4},
			jobs.QueuePayments:    {MaxWorkers: 4},
		}
		riverCfg.PeriodicJobs = []*river.PeriodicJob{
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Second),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.PresenceSweepArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance}
				},
				&river.PeriodicJobOpts{ID: "presence-sweep", RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Second),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.OfferSweepArgs{}, &river.InsertOpts{Queue: jobs.QueueDispatch}
				},
				&river.PeriodicJobOpts{ID: "offer-sweep", RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(10*time.Second),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.ReconcileArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance}
				},
				&river.PeriodicJobOpts{ID: "reconcile", RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(10*time.Second),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.SurgeComputeArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance}
				},
				&river.PeriodicJobOpts{ID: "surge-compute", RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(30*time.Second),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.DelayClassifyArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance}
				},
				&river.PeriodicJobOpts{ID: "delay-classify", RunOnStart: true},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(5*time.Minute),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.UnpaidOrderSweepArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance}
				},
				&river.PeriodicJobOpts{ID: "unpaid-order-sweep"},
			),
			river.NewPeriodicJob(
				river.PeriodicInterval(1*time.Hour),
				func() (river.JobArgs, *river.InsertOpts) {
					return jobs.CleanupIdempotencyArgs{}, &river.InsertOpts{Queue: jobs.QueueMaintenance}
				},
				&river.PeriodicJobOpts{ID: "cleanup-idempotency"},
			),
		}
	}

	return river.NewClient(riverpgxv5.New(pool), riverCfg)
}
