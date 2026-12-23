package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Metrics centralizes all Prometheus instruments for Tomato Live.
type Metrics struct {
	HTTPRequestsTotal    *prometheus.CounterVec
	HTTPRequestDuration  *prometheus.HistogramVec
	SSEActiveConnections prometheus.Gauge
	SSEPublishToSendLag  prometheus.Histogram
	PingsTotal           *prometheus.CounterVec
	PingIngestDuration   prometheus.Histogram
	DispatchReadyToOffer prometheus.Histogram
	DispatchReadyToAsgn  prometheus.Histogram
	OffersByOutcome      *prometheus.CounterVec
	DispatchNoCandidates prometheus.Counter
	RiderPendingConflict prometheus.Counter
	InvariantViolations  *prometheus.GaugeVec
	WebhooksByOutcome    *prometheus.CounterVec
	LLMRequestsTotal     *prometheus.CounterVec
	LLMRequestDuration   prometheus.Histogram
	LLMGuardFailures     prometheus.Counter
}

// New registers all Tomato Live metrics against the provided registerer.
func New(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	f := promauto.With(reg)
	return &Metrics{
		HTTPRequestsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tomato_http_requests_total",
			Help: "Total HTTP requests by method, route pattern, and status code.",
		}, []string{"method", "route", "status"}),
		HTTPRequestDuration: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "tomato_http_request_duration_seconds",
			Help:    "HTTP request latency distribution.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route"}),
		SSEActiveConnections: f.NewGauge(prometheus.GaugeOpts{
			Name: "tomato_sse_active_connections",
			Help: "Currently open SSE tracking streams on this replica.",
		}),
		SSEPublishToSendLag: f.NewHistogram(prometheus.HistogramOpts{
			Name:    "tomato_sse_publish_to_send_seconds",
			Help:    "Latency from event publish timestamp to SSE flush.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
		}),
		PingsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tomato_rider_pings_total",
			Help: "Total rider location pings by result (accepted, stale, rejected).",
		}, []string{"result"}),
		PingIngestDuration: f.NewHistogram(prometheus.HistogramOpts{
			Name:    "tomato_rider_ping_ingest_seconds",
			Help:    "Latency of the Redis Lua location ingest hot path.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1},
		}),
		DispatchReadyToOffer: f.NewHistogram(prometheus.HistogramOpts{
			Name:    "tomato_dispatch_ready_to_offer_seconds",
			Help:    "Elapsed time from order READY to first dispatch offer creation.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
		}),
		DispatchReadyToAsgn: f.NewHistogram(prometheus.HistogramOpts{
			Name:    "tomato_dispatch_ready_to_assigned_seconds",
			Help:    "Elapsed time from order READY to rider assignment.",
			Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300},
		}),
		OffersByOutcome: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tomato_dispatch_offers_total",
			Help: "Dispatch offers transitioned by outcome.",
		}, []string{"outcome"}),
		DispatchNoCandidates: f.NewCounter(prometheus.CounterOpts{
			Name: "tomato_dispatch_no_candidates_total",
			Help: "Number of dispatch attempts finding zero eligible riders in radius.",
		}),
		RiderPendingConflict: f.NewCounter(prometheus.CounterOpts{
			Name: "tomato_dispatch_rider_pending_conflicts_total",
			Help: "Unique-index conflicts prevented when two orders offered the same rider.",
		}),
		InvariantViolations: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tomato_invariant_violations",
			Help: "Count of violations detected by live invariant checker (must be 0).",
		}, []string{"invariant"}),
		WebhooksByOutcome: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tomato_payment_webhooks_total",
			Help: "Processed payment webhooks by outcome.",
		}, []string{"outcome"}),
		LLMRequestsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tomato_support_llm_requests_total",
			Help: "Support ask responses by mode (llm, deterministic, fallback).",
		}, []string{"mode"}),
		LLMRequestDuration: f.NewHistogram(prometheus.HistogramOpts{
			Name:    "tomato_support_llm_duration_seconds",
			Help:    "Latency of the AI support LLM tool loop.",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 4, 6, 8, 10},
		}),
		LLMGuardFailures: f.NewCounter(prometheus.CounterOpts{
			Name: "tomato_support_llm_guard_failures_total",
			Help: "Number of LLM answers rejected by deterministic claim verification.",
		}),
	}
}
