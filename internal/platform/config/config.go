package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration for the tomato binary.
type Config struct {
	ProcessMode   string // api | worker | all
	HTTPAddr      string
	PublicBaseURL string
	DatabaseURL   string
	RedisURL      string
	LogLevel      string

	// Auth
	JWTSecret          string
	JWTTTL             time.Duration
	JWTRefreshTTL      time.Duration
	AuthCookieSecure   bool
	AuthCookieSameSite string
	CORSAllowedOrigins []string
	AdminEmail         string
	AdminPassword      string

	// Payments
	PaymentWebhookSecret   string
	WebhookTolerance       time.Duration
	WebhookDuplicateStatus int
	AutoAcceptOnPayment    bool
	MockPaymentsEnabled    bool

	// Eval hooks
	EvalEndpointsEnabled  bool
	EvalRidersStartOnline bool
	EvalPrepSeconds       int
	EvalDefaultItemPaise  int64

	// Dispatch & presence
	OfferTTL              time.Duration
	RiderOfflineAfter     time.Duration
	RiderReleaseAfter     time.Duration
	DispatchRadiiKM       []float64
	DispatchExcludeWindow time.Duration
	DispatchConcurrency   int

	// Bonus feature flags
	BatchingEnabled     bool
	SurgeEnabled        bool
	SurgePricingEnabled bool
	RateLimitEnabled    bool

	// Tracking / SSE
	SSEMaxStreamsPerUser int
	SSEMaxStreamsTotal   int
	SSEKeepalive         time.Duration

	// AI support
	AnthropicAPIKey     string
	GroqAPIKey          string
	GroqModel           string
	GroqReasoningEffort string
	LLMModel            string
	LLMTimeout          time.Duration
}

// Load reads configuration from environment variables with safe defaults.
func Load() (Config, error) {
	cfg := Config{
		ProcessMode:            getEnv("PROCESS_MODE", "all"),
		HTTPAddr:               getEnv("HTTP_ADDR", ":8080"),
		PublicBaseURL:          strings.TrimRight(getEnv("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		DatabaseURL:            getEnv("DATABASE_URL", "postgres://tomato:tomato@localhost:5432/tomato?sslmode=disable"),
		RedisURL:               getEnv("REDIS_URL", "redis://localhost:6379/0"),
		LogLevel:               getEnv("LOG_LEVEL", "info"),
		JWTSecret:              getEnv("JWT_SECRET", "dev-insecure-secret-change-in-production-32bytes"),
		JWTTTL:                 getEnvDuration("JWT_TTL", 15*time.Minute),
		JWTRefreshTTL:          getEnvDuration("JWT_REFRESH_TTL", 30*24*time.Hour),
		AuthCookieSecure:       getEnvBool("AUTH_COOKIE_SECURE", true),
		AuthCookieSameSite:     strings.ToLower(getEnv("AUTH_COOKIE_SAME_SITE", "lax")),
		CORSAllowedOrigins:     getEnvCSV("CORS_ALLOWED_ORIGINS", []string{"http://localhost:5173", "http://127.0.0.1:5173", "https://tomato-live-rz4a.onrender.com", "https://tomato-aryan.vercel.app"}),
		AdminEmail:             getEnv("ADMIN_EMAIL", "admin@tomato.local"),
		AdminPassword:          getEnv("ADMIN_PASSWORD", "admin-dev-password"),
		PaymentWebhookSecret:   getEnv("PAYMENT_WEBHOOK_SECRET", "whsec_aiopen_r2_test"),
		WebhookTolerance:       time.Duration(getEnvInt("WEBHOOK_TOLERANCE_S", 300)) * time.Second,
		WebhookDuplicateStatus: getEnvInt("WEBHOOK_DUPLICATE_STATUS", 200),
		AutoAcceptOnPayment:    getEnvBool("AUTO_ACCEPT_ON_PAYMENT", true),
		MockPaymentsEnabled:    getEnvBool("MOCK_PAYMENTS_ENABLED", false),
		EvalEndpointsEnabled:   getEnvBool("EVAL_ENDPOINTS_ENABLED", false),
		EvalRidersStartOnline:  getEnvBool("EVAL_RIDERS_START_ONLINE", false),
		EvalPrepSeconds:        getEnvInt("EVAL_PREP_SECONDS", 600),
		EvalDefaultItemPaise:   rupeesStringToPaise(getEnv("EVAL_DEFAULT_ITEM_PRICE", "150.00"), 15000),
		OfferTTL:               time.Duration(getEnvInt("OFFER_TTL_S", 30)) * time.Second,
		RiderOfflineAfter:      time.Duration(getEnvInt("RIDER_OFFLINE_AFTER_S", 60)) * time.Second,
		RiderReleaseAfter:      time.Duration(getEnvInt("RIDER_RELEASE_AFTER_S", 180)) * time.Second,
		DispatchRadiiKM:        getEnvFloatSlice("DISPATCH_RADII_KM", []float64{5, 8, 12}),
		DispatchExcludeWindow:  time.Duration(getEnvInt("DISPATCH_EXCLUDE_WINDOW_S", 300)) * time.Second,
		DispatchConcurrency:    getEnvInt("DISPATCH_CONCURRENCY", 16),
		BatchingEnabled:        getEnvBool("BATCHING_ENABLED", true),
		SurgeEnabled:           getEnvBool("SURGE_ENABLED", true),
		SurgePricingEnabled:    getEnvBool("SURGE_PRICING_ENABLED", false),
		RateLimitEnabled:       getEnvBool("RATE_LIMIT_ENABLED", true),
		SSEMaxStreamsPerUser:   getEnvInt("SSE_MAX_STREAMS_PER_USER", 5),
		SSEMaxStreamsTotal:     getEnvInt("SSE_MAX_STREAMS_TOTAL", 1000),
		SSEKeepalive:           time.Duration(getEnvInt("SSE_KEEPALIVE_S", 15)) * time.Second,
		AnthropicAPIKey:        getEnv("ANTHROPIC_API_KEY", ""),
		GroqAPIKey:             getEnv("GROQ_API_KEY", ""),
		GroqModel:              getEnv("GROQ_MODEL", "openai/gpt-oss-120b"),
		GroqReasoningEffort:    getEnv("GROQ_REASONING_EFFORT", "low"),
		LLMModel:               getEnv("LLM_MODEL", "claude-opus-5-5"),
		LLMTimeout:             time.Duration(getEnvInt("LLM_TIMEOUT_MS", 10000)) * time.Millisecond,
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks critical invariants on configuration values.
func (c Config) Validate() error {
	switch c.ProcessMode {
	case "api", "worker", "all":
	default:
		return fmt.Errorf("invalid PROCESS_MODE %q: must be api, worker, or all", c.ProcessMode)
	}
	if len(c.JWTSecret) < 16 {
		return errors.New("JWT_SECRET must be at least 16 characters")
	}
	if c.JWTTTL <= 0 {
		return errors.New("JWT_TTL must be positive")
	}
	if c.JWTRefreshTTL <= 0 {
		return errors.New("JWT_REFRESH_TTL must be positive")
	}
	switch c.AuthCookieSameSite {
	case "strict", "lax":
	case "none":
		if !c.AuthCookieSecure {
			return errors.New("AUTH_COOKIE_SECURE must be true when AUTH_COOKIE_SAME_SITE=none")
		}
	default:
		return fmt.Errorf("AUTH_COOKIE_SAME_SITE must be strict, lax, or none, got %q", c.AuthCookieSameSite)
	}
	if len(c.CORSAllowedOrigins) == 0 {
		return errors.New("CORS_ALLOWED_ORIGINS must contain at least one origin")
	}
	for _, origin := range c.CORSAllowedOrigins {
		parsed, err := url.Parse(origin)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
			parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			return fmt.Errorf("CORS_ALLOWED_ORIGINS contains invalid origin %q", origin)
		}
	}
	if c.DatabaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	if c.RedisURL == "" {
		return errors.New("REDIS_URL is required")
	}
	if c.OfferTTL <= 0 {
		return errors.New("OFFER_TTL_S must be positive")
	}
	if c.RiderOfflineAfter <= 0 {
		return errors.New("RIDER_OFFLINE_AFTER_S must be positive")
	}
	if len(c.DispatchRadiiKM) == 0 {
		return errors.New("DISPATCH_RADII_KM must contain at least one radius")
	}
	if c.DispatchConcurrency < 1 {
		return errors.New("DISPATCH_CONCURRENCY must be >= 1")
	}
	if c.WebhookDuplicateStatus != 200 && c.WebhookDuplicateStatus != 409 {
		return fmt.Errorf("WEBHOOK_DUPLICATE_STATUS must be 200 or 409, got %d", c.WebhookDuplicateStatus)
	}
	return nil
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func getEnvBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return b
}

func getEnvInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

func getEnvDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return d
}

func getEnvCSV(key string, def []string) []string {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if origin := strings.TrimSpace(p); origin != "" {
			out = append(out, origin)
		}
	}
	return out
}

func getEnvFloatSlice(key string, def []float64) []float64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	parts := strings.Split(v, ",")
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || f <= 0 {
			return def
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return def
	}
	return out
}

func rupeesStringToPaise(s string, def int64) int64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f <= 0 {
		return def
	}
	return int64(math.Round(f * 100))
}
