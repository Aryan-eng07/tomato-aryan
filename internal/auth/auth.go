package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/tomato-live/tomato/internal/httpapi"
)

// Role constants enforced across API handlers and Postgres CHECK constraints.
const (
	RoleCustomer   = "CUSTOMER"
	RoleRestaurant = "RESTAURANT"
	RoleRider      = "RIDER"
	RoleAdmin      = "ADMIN"
)

// Principal represents an authenticated caller extracted from a verified JWT.
type Principal struct {
	UserID uuid.UUID `json:"id"`
	Role   string    `json:"role"`
	Email  string    `json:"email,omitempty"`
}

type claims struct {
	Role  string `json:"role"`
	Email string `json:"email,omitempty"`
	jwt.RegisteredClaims
}

// Service handles JWT signing/verification and password hashing.
type Service struct {
	secret         []byte
	ttl            time.Duration
	refreshTTL     time.Duration
	cookieSecure   bool
	cookieSameSite http.SameSite
	allowedOrigins map[string]struct{}
}

type ServiceSettings struct {
	RefreshTTL     time.Duration
	CookieSecure   bool
	CookieSameSite string
	AllowedOrigins []string
}

func NewService(secret string, ttl time.Duration, settings ...ServiceSettings) *Service {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	refreshTTL := 30 * 24 * time.Hour
	cookieSecure := true
	cookieSameSite := http.SameSiteLaxMode
	allowedOrigins := make(map[string]struct{})
	if len(settings) > 0 {
		setting := settings[0]
		if setting.RefreshTTL > 0 {
			refreshTTL = setting.RefreshTTL
		}
		cookieSecure = setting.CookieSecure
		switch strings.ToLower(setting.CookieSameSite) {
		case "strict":
			cookieSameSite = http.SameSiteStrictMode
		case "none":
			cookieSameSite = http.SameSiteNoneMode
		}
		for _, origin := range setting.AllowedOrigins {
			allowedOrigins[origin] = struct{}{}
		}
	}
	return &Service{
		secret:         []byte(secret),
		ttl:            ttl,
		refreshTTL:     refreshTTL,
		cookieSecure:   cookieSecure,
		cookieSameSite: cookieSameSite,
		allowedOrigins: allowedOrigins,
	}
}

func (s *Service) allowsBrowserOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	_, ok := s.allowedOrigins[origin]
	return ok
}

type issuedTokens struct {
	accessToken      string
	refreshToken     string
	refreshExpiresAt time.Time
}

func (s *Service) issueSession(ctx context.Context, pool *pgxpool.Pool, userID uuid.UUID, role, email string) (issuedTokens, error) {
	accessToken, err := s.MintToken(userID, role, email)
	if err != nil {
		return issuedTokens{}, err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM refresh_tokens WHERE family_expires_at <= now()`); err != nil {
		return issuedTokens{}, err
	}
	refreshToken, err := newRefreshToken()
	if err != nil {
		return issuedTokens{}, err
	}
	familyID, err := uuid.NewRandom()
	if err != nil {
		return issuedTokens{}, err
	}
	familyExpiresAt := time.Now().UTC().Add(s.refreshTTL)
	hash := sha256.Sum256([]byte(refreshToken))
	_, err = pool.Exec(ctx, `
		INSERT INTO refresh_tokens (token_hash, user_id, family_id, expires_at, family_expires_at)
		VALUES ($1, $2, $3, $4, $4)
	`, hash[:], userID, familyID, familyExpiresAt)
	if err != nil {
		return issuedTokens{}, err
	}
	return issuedTokens{accessToken: accessToken, refreshToken: refreshToken, refreshExpiresAt: familyExpiresAt}, nil
}

func (s *Service) rotateRefreshToken(ctx context.Context, pool *pgxpool.Pool, raw string) (issuedTokens, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return issuedTokens{}, err
	}
	defer tx.Rollback(ctx)

	hash := sha256.Sum256([]byte(raw))
	var userID, familyID uuid.UUID
	var expiresAt, familyExpiresAt time.Time
	var revoked bool
	err = tx.QueryRow(ctx, `
		SELECT user_id, family_id, expires_at, family_expires_at, revoked_at IS NOT NULL
		FROM refresh_tokens
		WHERE token_hash = $1
		FOR UPDATE
	`, hash[:]).Scan(&userID, &familyID, &expiresAt, &familyExpiresAt, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return issuedTokens{}, errInvalidRefreshToken
	}
	if err != nil {
		return issuedTokens{}, err
	}
	if revoked || !expiresAt.After(time.Now().UTC()) || !familyExpiresAt.After(time.Now().UTC()) {
		if _, err := tx.Exec(ctx, `
			UPDATE refresh_tokens SET revoked_at = COALESCE(revoked_at, now())
			WHERE family_id = $1
		`, familyID); err != nil {
			return issuedTokens{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return issuedTokens{}, err
		}
		return issuedTokens{}, errInvalidRefreshToken
	}

	var role string
	var email *string
	if err := tx.QueryRow(ctx, `SELECT role, email FROM users WHERE id = $1`, userID).Scan(&role, &email); err != nil {
		return issuedTokens{}, err
	}
	emailValue := ""
	if email != nil {
		emailValue = *email
	}
	accessToken, err := s.MintToken(userID, role, emailValue)
	if err != nil {
		return issuedTokens{}, err
	}
	refreshToken, err := newRefreshToken()
	if err != nil {
		return issuedTokens{}, err
	}
	newHash := sha256.Sum256([]byte(refreshToken))
	if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = now() WHERE token_hash = $1`, hash[:]); err != nil {
		return issuedTokens{}, err
	}
	newExpiresAt := time.Now().UTC().Add(s.refreshTTL)
	if familyExpiresAt.Before(newExpiresAt) {
		newExpiresAt = familyExpiresAt
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO refresh_tokens (token_hash, user_id, family_id, expires_at, family_expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, newHash[:], userID, familyID, newExpiresAt, familyExpiresAt); err != nil {
		return issuedTokens{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return issuedTokens{}, err
	}
	return issuedTokens{accessToken: accessToken, refreshToken: refreshToken, refreshExpiresAt: newExpiresAt}, nil
}

func (s *Service) revokeRefreshToken(ctx context.Context, pool *pgxpool.Pool, raw string) error {
	hash := sha256.Sum256([]byte(raw))
	var familyID uuid.UUID
	err := pool.QueryRow(ctx, `SELECT family_id FROM refresh_tokens WHERE token_hash = $1`, hash[:]).Scan(&familyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		UPDATE refresh_tokens SET revoked_at = COALESCE(revoked_at, now())
		WHERE family_id = $1
	`, familyID)
	return err
}

func newRefreshToken() (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

func (s *Service) refreshCookie(raw string, expiresAt time.Time) string {
	maxAge := int(time.Until(expiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	return (&http.Cookie{
		Name:     refreshCookieName,
		Value:    raw,
		Path:     "/api/auth",
		HttpOnly: true,
		Secure:   s.cookieSecure,
		SameSite: s.cookieSameSite,
		MaxAge:   maxAge,
		Expires:  expiresAt,
	}).String()
}

func (s *Service) clearRefreshCookie() string {
	return (&http.Cookie{
		Name:     refreshCookieName,
		Value:    "",
		Path:     "/api/auth",
		HttpOnly: true,
		Secure:   s.cookieSecure,
		SameSite: s.cookieSameSite,
		MaxAge:   -1,
	}).String()
}

func refreshTokenFromCookieHeader(header string) string {
	req := &http.Request{Header: http.Header{"Cookie": []string{header}}}
	cookie, err := req.Cookie(refreshCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

const refreshCookieName = "tomato_refresh"

var errInvalidRefreshToken = errors.New("invalid refresh token")

// MintToken issues a signed HS256 JWT for the given user and role.
func (s *Service) MintToken(userID uuid.UUID, role, email string) (string, error) {
	now := time.Now().UTC()
	c := claims{
		Role:  role,
		Email: email,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.ttl)),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, c)
	return tok.SignedString(s.secret)
}

// VerifyToken validates signature, algorithm, and expiry, returning the Principal.
func (s *Service) VerifyToken(raw string) (Principal, *httpapi.APIError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Authentication required")
	}

	var c claims
	tok, err := jwt.ParseWithClaims(raw, &c, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return s.secret, nil
	})
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeTokenExpired, "Token has expired")
		}
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Invalid authentication token")
	}
	if !tok.Valid {
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Invalid authentication token")
	}
	uid, err := uuid.Parse(c.Subject)
	if err != nil {
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Invalid token subject")
	}
	switch c.Role {
	case RoleCustomer, RoleRestaurant, RoleRider, RoleAdmin:
	default:
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Invalid token role")
	}
	return Principal{UserID: uid, Role: c.Role, Email: c.Email}, nil
}

// HashPassword hashes a plaintext password with bcrypt.
func HashPassword(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// CheckPassword verifies a bcrypt hash against a plaintext password.
func CheckPassword(hash, password string) bool {
	if hash == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

type principalCtxKey struct{}

// WithPrincipal attaches the authenticated Principal to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

// FromContext retrieves the Principal from ctx.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(Principal)
	return p, ok
}

// MustPrincipal returns the Principal from ctx or an UNAUTHENTICATED APIError.
func MustPrincipal(ctx context.Context) (Principal, *httpapi.APIError) {
	p, ok := FromContext(ctx)
	if !ok {
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Authentication required")
	}
	return p, nil
}

// ExtractToken pulls a bearer JWT from Authorization header, or ?token= when allowQuery is true.
func ExtractToken(r *http.Request, allowQuery bool) string {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(hdr), "bearer ") {
		return strings.TrimSpace(hdr[7:])
	}
	if allowQuery {
		if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
			return q
		}
	}
	return ""
}

// Authenticate extracts and verifies a JWT from an HTTP request.
func (s *Service) Authenticate(r *http.Request, allowQuery bool) (Principal, *httpapi.APIError) {
	raw := ExtractToken(r, allowQuery)
	if raw == "" {
		return Principal{}, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Missing bearer token")
	}
	return s.VerifyToken(raw)
}

// Middleware requires a valid JWT (Authorization header, or ?token= if allowQuery).
func (s *Service) Middleware(allowQuery bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, apiErr := s.Authenticate(r, allowQuery)
			if apiErr != nil {
				httpapi.WriteError(w, r, apiErr)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
		})
	}
}

// RequireRoles checks that the caller holds one of the allowed roles.
func RequireRoles(p Principal, roles ...string) *httpapi.APIError {
	for _, r := range roles {
		if p.Role == r {
			return nil
		}
	}
	return httpapi.ErrForbidden(httpapi.CodeForbidden, "Insufficient role for this operation")
}
