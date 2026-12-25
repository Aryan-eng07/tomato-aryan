package config

import (
	"testing"
	"time"
)

func TestValidateRequiresSecureCookiesForSameSiteNone(t *testing.T) {
	cfg := Config{
		ProcessMode:            "all",
		JWTSecret:              "test-secret-long-enough",
		JWTTTL:                 15 * time.Minute,
		JWTRefreshTTL:          30 * 24 * time.Hour,
		AuthCookieSameSite:     "none",
		CORSAllowedOrigins:     []string{"https://app.example.com"},
		DatabaseURL:            "postgres://localhost/test",
		RedisURL:               "redis://localhost",
		WebhookDuplicateStatus: 200,
		OfferTTL:               time.Second,
		RiderOfflineAfter:      time.Second,
		DispatchRadiiKM:        []float64{5},
		DispatchConcurrency:    1,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected insecure SameSite=None configuration to be rejected")
	}

	cfg.AuthCookieSecure = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("secure SameSite=None configuration rejected: %v", err)
	}
}

func TestValidateRejectsCORSURLsThatAreNotOrigins(t *testing.T) {
	cfg := Config{
		ProcessMode:            "all",
		JWTSecret:              "test-secret-long-enough",
		JWTTTL:                 15 * time.Minute,
		JWTRefreshTTL:          30 * 24 * time.Hour,
		AuthCookieSecure:       true,
		AuthCookieSameSite:     "lax",
		CORSAllowedOrigins:     []string{"https://app.example.com/path"},
		DatabaseURL:            "postgres://localhost/test",
		RedisURL:               "redis://localhost",
		WebhookDuplicateStatus: 200,
		OfferTTL:               time.Second,
		RiderOfflineAfter:      time.Second,
		DispatchRadiiKM:        []float64{5},
		DispatchConcurrency:    1,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected CORS URL with a path to be rejected")
	}
}
