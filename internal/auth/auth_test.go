package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestDefaultAccessTokenLifetimeIs15Minutes(t *testing.T) {
	svc := NewService("test-secret", 0)
	token, err := svc.MintToken(uuid.New(), RoleCustomer, "user@example.com")
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := jwt.ParseWithClaims(token, &claims{}, func(*jwt.Token) (any, error) {
		return []byte("test-secret"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	registered := parsed.Claims.(*claims).RegisteredClaims
	if got := registered.ExpiresAt.Time.Sub(registered.IssuedAt.Time); got != 15*time.Minute {
		t.Fatalf("access-token lifetime = %s, want 15m", got)
	}
}

func TestRefreshCookieSecurityAttributes(t *testing.T) {
	svc := NewService("test-secret", time.Minute, ServiceSettings{
		RefreshTTL:     30 * 24 * time.Hour,
		CookieSecure:   true,
		CookieSameSite: "none",
	})

	cookie := svc.refreshCookie("opaque-refresh-value", time.Now().Add(time.Hour))
	for _, attribute := range []string{
		"HttpOnly",
		"Secure",
		"SameSite=None",
		"Path=/api/auth",
		"opaque-refresh-value",
	} {
		if !strings.Contains(cookie, attribute) {
			t.Errorf("refresh cookie %q missing %q", cookie, attribute)
		}
	}
}

func TestRefreshTokenIsRandomAndCookieParserSelectsNamedCookie(t *testing.T) {
	first, err := newRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("generated refresh tokens must differ")
	}
	if got := refreshTokenFromCookieHeader("other=value; tomato_refresh=" + first); got != first {
		t.Fatalf("parsed refresh token = %q, want generated token", got)
	}
}

func TestBrowserOriginMustBeExplicitlyAllowed(t *testing.T) {
	svc := NewService("test-secret", time.Minute, ServiceSettings{
		CookieSecure:   true,
		CookieSameSite: "lax",
		AllowedOrigins: []string{"https://app.example.com"},
	})
	if !svc.allowsBrowserOrigin("https://app.example.com") {
		t.Fatal("configured browser origin should be allowed")
	}
	if svc.allowsBrowserOrigin("https://untrusted.example") {
		t.Fatal("unconfigured browser origin should be rejected")
	}
	if !svc.allowsBrowserOrigin("") {
		t.Fatal("requests without a browser Origin should remain supported")
	}
}
