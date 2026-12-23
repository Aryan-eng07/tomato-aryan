package db

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/tomato-live/tomato/db/migrations"
)

// AfterCommitHook executes side effects (e.g. Redis publishes) only after a DB commit succeeds.
type AfterCommitHook func(ctx context.Context)

// Tx wraps pgx.Tx with deferred post-commit callbacks.
type Tx struct {
	pgx.Tx
	hooks []AfterCommitHook
}

// AfterCommit registers a function to run strictly after the transaction commits.
func (t *Tx) AfterCommit(fn AfterCommitHook) {
	if fn != nil {
		t.hooks = append(t.hooks, fn)
	}
}

// Connect establishes a pooled PostgreSQL connection and verifies reachability.
func Connect(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 25
	cfg.MinConns = 2
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// InTx executes fn inside a READ COMMITTED transaction, retrying up to 3 times with jitter
// on PostgreSQL serialization failure (40001) or deadlock detected (40P01).
// Post-commit hooks run only if the transaction commits without error.
func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx *Tx) error) error {
	const maxAttempts = 3
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		rawTx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			return fmt.Errorf("begin tx: %w", err)
		}
		wrapped := &Tx{Tx: rawTx}
		err = fn(wrapped)
		if err != nil {
			_ = rawTx.Rollback(ctx)
			if isRetryablePGError(err) && attempt < maxAttempts {
				lastErr = err
				jitter := time.Duration(10+rand.IntN(40)) * time.Millisecond
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(jitter * time.Duration(attempt)):
					continue
				}
			}
			return err
		}
		if err := rawTx.Commit(ctx); err != nil {
			_ = rawTx.Rollback(ctx)
			if isRetryablePGError(err) && attempt < maxAttempts {
				lastErr = err
				jitter := time.Duration(10+rand.IntN(40)) * time.Millisecond
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(jitter * time.Duration(attempt)):
					continue
				}
			}
			return fmt.Errorf("commit tx: %w", err)
		}
		for _, h := range wrapped.hooks {
			h(ctx)
		}
		return nil
	}
	return lastErr
}

// isRetryablePGError checks for SQLSTATE 40001 (serialization_failure) or 40P01 (deadlock_detected).
func isRetryablePGError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "40001" || pgErr.Code == "40P01"
	}
	return false
}

// IsUniqueViolation checks for SQLSTATE 23505 (unique_violation).
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return false
}

// IsCheckViolation checks for SQLSTATE 23514 (check_violation).
func IsCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23514"
	}
	return false
}

// RunMigrations applies embedded goose SQL migrations followed by River's own migrations.
func RunMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set goose dialect: %w", err)
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer sqlDB.Close()

	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		return fmt.Errorf("run goose migrations: %w", err)
	}

	riverMigrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return fmt.Errorf("init river migrator: %w", err)
	}
	if _, err := riverMigrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("run river migrations: %w", err)
	}
	return nil
}
