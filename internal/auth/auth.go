package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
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
	secret []byte
	ttl    time.Duration
}

func NewService(secret string, ttl time.Duration) *Service {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Service{
		secret: []byte(secret),
		ttl:    ttl,
	}
}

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
