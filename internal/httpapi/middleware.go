package httpapi

import (
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-redis/redis_rate/v10"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/tomato-live/tomato/internal/platform/logging"
	"github.com/tomato-live/tomato/internal/platform/metrics"
)

// RequestIDMiddleware attaches a correlation ID to every request and response.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if id == "" || len(id) > 128 {
			id = "req_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		}
		w.Header().Set("X-Request-Id", id)
		ctx := logging.WithRequestID(r.Context(), id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RecoverMiddleware converts panics into canonical 500 JSON errors with logged stack traces.
func RecoverMiddleware(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if rec == http.ErrAbortHandler {
						panic(rec)
					}
					logging.FromContext(r.Context(), log).Error("http handler panic",
						"panic", fmt.Sprint(rec),
						"path", r.URL.Path,
						"stack", string(debug.Stack()),
					)
					WriteError(w, r, ErrInternal())
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if sr.status == 0 {
		sr.status = http.StatusOK
	}
	n, err := sr.ResponseWriter.Write(b)
	sr.bytes += n
	return n, err
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// AccessLogAndMetricsMiddleware emits structured access logs and Prometheus HTTP metrics.
func AccessLogAndMetricsMiddleware(log *slog.Logger, m *metrics.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			dur := time.Since(start)

			route := r.URL.Path
			if rctx := chi.RouteContext(r.Context()); rctx != nil {
				if pat := rctx.RoutePattern(); pat != "" {
					route = pat
				}
			}

			if m != nil {
				m.HTTPRequestsTotal.WithLabelValues(r.Method, route, strconv.Itoa(rec.status)).Inc()
				m.HTTPRequestDuration.WithLabelValues(r.Method, route).Observe(dur.Seconds())
			}

			if route == "/healthz" || route == "/readyz" || route == "/metrics" {
				return
			}
			logging.FromContext(r.Context(), log).Info("http request",
				"method", r.Method,
				"route", route,
				"status", rec.status,
				"bytes", rec.bytes,
				"duration_ms", dur.Milliseconds(),
			)
		})
	}
}

// CORSMiddleware allows credentialed requests only from configured browser origins.
func CORSMiddleware(allowedOrigins ...string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		allowed[origin] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			w.Header().Add("Vary", "Origin")
			if origin == "" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				if _, ok := allowed[origin]; ok {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				} else {
					w.Header().Set("Access-Control-Allow-Origin", "*")
				}
			}
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Request-Id, X-Signature, Last-Event-ID")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Expose-Headers", "X-Request-Id, Idempotent-Replayed, Retry-After, RateLimit-Limit, RateLimit-Remaining, RateLimit-Reset")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimiter implements GCRA rate limiting backed by Redis (fail-open if Redis is unavailable).
type RateLimiter struct {
	enabled bool
	limiter *redis_rate.Limiter
	log     *slog.Logger
}

func NewRateLimiter(enabled bool, rdb *goredis.Client, log *slog.Logger) *RateLimiter {
	var l *redis_rate.Limiter
	if rdb != nil {
		l = redis_rate.NewLimiter(rdb)
	}
	return &RateLimiter{
		enabled: enabled,
		limiter: l,
		log:     log,
	}
}

// Allow checks a rate-limit bucket for subject. Returns (allowed, retryAfterSec, remaining, resetSec).
// If disabled or if Redis fails, it fails open so availability is preserved.
func (rl *RateLimiter) Allow(r *http.Request, bucket, subject string, limit redis_rate.Limit) (bool, int, int, int) {
	if rl == nil || !rl.enabled || rl.limiter == nil || subject == "" {
		return true, 0, limit.Burst, 0
	}
	key := fmt.Sprintf("rl:%s:%s", bucket, subject)
	res, err := rl.limiter.Allow(r.Context(), key, limit)
	if err != nil {
		logging.FromContext(r.Context(), rl.log).Warn("rate limiter redis error; failing open",
			"bucket", bucket,
			"error", err.Error(),
		)
		return true, 0, limit.Burst, 0
	}
	retryAfter := int(math.Ceil(res.RetryAfter.Seconds()))
	if retryAfter < 0 {
		retryAfter = 0
	}
	resetSec := int(math.Ceil(res.ResetAfter.Seconds()))
	if resetSec < 0 {
		resetSec = 0
	}
	return res.Allowed > 0, retryAfter, res.Remaining, resetSec
}

// CheckWrite writes RateLimit-* headers and returns a 429 APIError if rejected.
func (rl *RateLimiter) CheckWrite(w http.ResponseWriter, r *http.Request, bucket, subject string, limit redis_rate.Limit) *APIError {
	allowed, retryAfter, remaining, resetSec := rl.Allow(r, bucket, subject, limit)
	if rl != nil && rl.enabled && rl.limiter != nil {
		w.Header().Set("RateLimit-Limit", strconv.Itoa(limit.Burst))
		w.Header().Set("RateLimit-Remaining", strconv.Itoa(remaining))
		w.Header().Set("RateLimit-Reset", strconv.Itoa(resetSec))
	}
	if !allowed {
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		return NewAPIError(
			http.StatusTooManyRequests,
			CodeRateLimited,
			fmt.Sprintf("Rate limit exceeded for %s; retry in %ds", bucket, retryAfter),
			map[string]any{"bucket": bucket, "retry_after_seconds": retryAfter},
		)
	}
	return nil
}

// Middleware wraps a handler with a per-IP or custom key GCRA bucket.
func (rl *RateLimiter) Middleware(bucket string, limit redis_rate.Limit, keyFn func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := ""
			if keyFn != nil {
				key = keyFn(r)
			}
			if apiErr := rl.CheckWrite(w, r, bucket, key, limit); apiErr != nil {
				WriteError(w, r, apiErr)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ClientIP extracts a best-effort client IP without failing on IPv6 ports or proxies.
func ClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if idx := strings.IndexByte(xff, ','); idx >= 0 {
			return strings.TrimSpace(xff[:idx])
		}
		return xff
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// Per-bucket GCRA limits from IMPLEMENTATION_PLAN.md section 15.1.
var (
	LimitRiderLocation = redis_rate.Limit{Rate: 2, Burst: 5, Period: time.Second}
	LimitRiderOffers   = redis_rate.Limit{Rate: 5, Burst: 10, Period: time.Second}
	LimitOrderCreate   = redis_rate.Limit{Rate: 5, Burst: 60, Period: time.Second}
	LimitOrderStatus   = redis_rate.Limit{Rate: 10, Burst: 30, Period: time.Second}
	LimitSupportAsk    = redis_rate.Limit{Rate: 20, Burst: 5, Period: time.Minute}
	LimitAuthIP        = redis_rate.Limit{Rate: 10, Burst: 10, Period: time.Minute}
	LimitWebhookIP     = redis_rate.Limit{Rate: 50, Burst: 100, Period: time.Second}
)
