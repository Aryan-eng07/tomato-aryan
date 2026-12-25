package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/platform/metrics"
)

// Server bundles the chi router and Huma API instance.
type Server struct {
	Router chi.Router
	API    huma.API
}

// NewServer constructs the HTTP router, Huma v2 API (with /docs and /openapi.json),
// canonical error handling, middleware, and platform probes.
func NewServer(log *slog.Logger, m *metrics.Metrics, pool *pgxpool.Pool, rdb *goredis.Client, corsAllowedOrigins []string) *Server {
	InstallHumaErrorHandler()

	r := chi.NewRouter()
	r.Use(RequestIDMiddleware)
	r.Use(RecoverMiddleware(log))
	r.Use(CORSMiddleware(corsAllowedOrigins...))
	r.Use(AccessLogAndMetricsMiddleware(log, m))

	// Root index for quick discovery.
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{
			"service": "tomato-live",
			"version": "2.0.0",
			"status":  "ok",
			"links": map[string]string{
				"docs":    "/docs",
				"openapi": "/openapi.json",
				"demo":    "/demo/",
				"health":  "/healthz",
				"ready":   "/readyz",
				"metrics": "/metrics",
			},
		})
	})

	// Liveness probe.
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	})

	// Readiness probe checks PostgreSQL and Redis reachability.
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		checks := map[string]string{"postgres": "ok", "redis": "ok"}
		ready := true
		if pool == nil || pool.Ping(ctx) != nil {
			checks["postgres"] = "down"
			ready = false
		}
		if rdb == nil || rdb.Ping(ctx).Err() != nil {
			checks["redis"] = "down"
			ready = false
		}

		w.Header().Set("Content-Type", "application/json")
		if ready {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ready": ready, "checks": checks})
	})

	// Prometheus metrics endpoint.
	r.Handle("/metrics", promhttp.Handler())

	// Canonical 404/405 envelopes for unmatched chi routes.
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, ErrNotFound(CodeNotFound, "Route not found"))
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, r, NewAPIError(http.StatusMethodNotAllowed, CodeValidationFailed, "Method not allowed", nil))
	})

	cfg := huma.DefaultConfig("Tomato Live API", "2.0.0")
	cfg.Info.Description = "Order dispatch, concurrency-safe assignment, payment webhook, live SSE tracking, and grounded AI support backend."
	cfg.DocsPath = "/docs"
	cfg.OpenAPIPath = "/openapi"
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"bearerAuth": {
			Type:         "http",
			Scheme:       "bearer",
			BearerFormat: "JWT",
		},
	}

	api := humachi.New(r, cfg)

	return &Server{
		Router: r,
		API:    api,
	}
}

// WriteJSON sends a JSON response with explicit HTTP status code.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
