package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORSMiddlewareAllowsCredentialsOnlyForConfiguredOrigins(t *testing.T) {
	handler := CORSMiddleware("https://app.example.com")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	allowed := httptest.NewRecorder()
	allowedRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	allowedRequest.Header.Set("Origin", "https://app.example.com")
	handler.ServeHTTP(allowed, allowedRequest)
	if got := allowed.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("allowed origin response = %q", got)
	}
	if got := allowed.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("allowed credentials response = %q, want true", got)
	}
	if got := allowed.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("allowed origin Vary header = %q, want Origin", got)
	}

	unlisted := httptest.NewRecorder()
	unlistedRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	unlistedRequest.Header.Set("Origin", "https://untrusted.example")
	handler.ServeHTTP(unlisted, unlistedRequest)
	if got := unlisted.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("unlisted origin response = %q, want wildcard without credentials", got)
	}
	if got := unlisted.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("unlisted origin received credential permission %q", got)
	}
}
