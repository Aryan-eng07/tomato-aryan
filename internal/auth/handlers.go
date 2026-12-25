package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tomato-live/tomato/internal/httpapi"
	"github.com/tomato-live/tomato/internal/platform/db"
)

// SeedAdmin ensures an admin user exists using configured credentials.
func SeedAdmin(ctx context.Context, pool *pgxpool.Pool, email, password string) error {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" || password == "" {
		return nil
	}
	var exists bool
	err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE email = $1)`, email).Scan(&exists)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO users (role, email, password_hash, display_name)
		VALUES ('ADMIN', $1, $2, 'System Admin')
		ON CONFLICT (email) DO NOTHING
	`, email, hash)
	return err
}

// RegisterRoutes attaches auth endpoints onto the Huma API.
func RegisterRoutes(api huma.API, pool *pgxpool.Pool, svc *Service, rl *httpapi.RateLimiter) {
	type registerReq struct {
		Body struct {
			Role        string   `json:"role" enum:"CUSTOMER,RESTAURANT,RIDER" doc:"Account role (ADMIN is seeded from env only)"`
			Email       string   `json:"email" minLength:"3" maxLength:"255"`
			Password    string   `json:"password" minLength:"6" maxLength:"128"`
			DisplayName string   `json:"display_name" minLength:"1" maxLength:"120"`
			Lat         *float64 `json:"lat,omitempty" minimum:"-90" maximum:"90"`
			Lng         *float64 `json:"lng,omitempty" minimum:"-180" maximum:"180"`
			Capacity    int      `json:"capacity,omitempty" minimum:"1" maximum:"10"`
			PrepEstS    int      `json:"prep_estimate_s,omitempty" minimum:"60" maximum:"7200"`
		}
	}
	type authResp struct {
		Body struct {
			ID          string `json:"id"`
			Role        string `json:"role"`
			Email       string `json:"email"`
			DisplayName string `json:"display_name"`
			Token       string `json:"token"`
		}
	}

	huma.Register(api, huma.Operation{
		OperationID:   "auth-register",
		Method:        http.MethodPost,
		Path:          "/api/auth/register",
		Summary:       "Register a customer, restaurant, or rider account",
		Tags:          []string{"Auth"},
		DefaultStatus: http.StatusCreated,
	}, func(ctx context.Context, input *registerReq) (*authResp, error) {
		role := strings.ToUpper(strings.TrimSpace(input.Body.Role))
		if role != RoleCustomer && role != RoleRestaurant && role != RoleRider {
			return nil, httpapi.ErrBadRequest(httpapi.CodeValidationFailed, "role must be CUSTOMER, RESTAURANT, or RIDER", nil)
		}
		email := strings.ToLower(strings.TrimSpace(input.Body.Email))
		hash, err := HashPassword(input.Body.Password)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}

		var uid uuid.UUID
		err = db.InTx(ctx, pool, func(tx *db.Tx) error {
			err := tx.QueryRow(ctx, `
				INSERT INTO users (role, email, password_hash, display_name)
				VALUES ($1, $2, $3, $4)
				RETURNING id
			`, role, email, hash, strings.TrimSpace(input.Body.DisplayName)).Scan(&uid)
			if err != nil {
				return err
			}
			switch role {
			case RoleCustomer:
				_, err = tx.Exec(ctx, `
					INSERT INTO customers (id, default_lat, default_lng) VALUES ($1, $2, $3)
				`, uid, input.Body.Lat, input.Body.Lng)
			case RoleRestaurant:
				lat, lng := 12.9716, 77.5946
				if input.Body.Lat != nil {
					lat = *input.Body.Lat
				}
				if input.Body.Lng != nil {
					lng = *input.Body.Lng
				}
				prep := input.Body.PrepEstS
				if prep <= 0 {
					prep = 900
				}
				_, err = tx.Exec(ctx, `
					INSERT INTO restaurants (id, lat, lng, prep_estimate_s) VALUES ($1, $2, $3, $4)
				`, uid, lat, lng, prep)
			case RoleRider:
				capVal := input.Body.Capacity
				if capVal <= 0 {
					capVal = 2
				}
				_, err = tx.Exec(ctx, `
					INSERT INTO riders (id, capacity) VALUES ($1, $2)
				`, uid, capVal)
			}
			return err
		})
		if err != nil {
			if db.IsUniqueViolation(err) {
				return nil, httpapi.ErrConflict("EMAIL_EXISTS", "An account with this email already exists", nil)
			}
			return nil, httpapi.ErrInternal()
		}

		tok, err := svc.MintToken(uid, role, email)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		resp := &authResp{}
		resp.Body.ID = uid.String()
		resp.Body.Role = role
		resp.Body.Email = email
		resp.Body.DisplayName = strings.TrimSpace(input.Body.DisplayName)
		resp.Body.Token = tok
		return resp, nil
	})

	type loginReq struct {
		Body struct {
			Email    string `json:"email" minLength:"3"`
			Password string `json:"password" minLength:"1"`
		}
	}

	huma.Register(api, huma.Operation{
		OperationID: "auth-login",
		Method:      http.MethodPost,
		Path:        "/api/auth/login",
		Summary:     "Authenticate with email and password",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, input *loginReq) (*authResp, error) {
		email := strings.ToLower(strings.TrimSpace(input.Body.Email))
		var uid uuid.UUID
		var role, displayName string
		var hash *string
		err := pool.QueryRow(ctx, `
			SELECT id, role, display_name, password_hash FROM users WHERE email = $1
		`, email).Scan(&uid, &role, &displayName, &hash)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Invalid email or password")
			}
			return nil, httpapi.ErrInternal()
		}
		if hash == nil || !CheckPassword(*hash, input.Body.Password) {
			return nil, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Invalid email or password")
		}
		tok, err := svc.MintToken(uid, role, email)
		if err != nil {
			return nil, httpapi.ErrInternal()
		}
		resp := &authResp{}
		resp.Body.ID = uid.String()
		resp.Body.Role = role
		resp.Body.Email = email
		resp.Body.DisplayName = displayName
		resp.Body.Token = tok
		return resp, nil
	})

	type meReq struct {
		Authorization string `header:"Authorization" doc:"Bearer JWT"`
	}
	type meResp struct {
		Body struct {
			ID          string `json:"id"`
			Role        string `json:"role"`
			Email       string `json:"email,omitempty"`
			DisplayName string `json:"display_name"`
		}
	}

	huma.Register(api, huma.Operation{
		OperationID: "auth-me",
		Method:      http.MethodGet,
		Path:        "/api/auth/me",
		Summary:     "Return the authenticated caller profile",
		Tags:        []string{"Auth"},
		Security:    []map[string][]string{{"bearerAuth": {}}},
	}, func(ctx context.Context, input *meReq) (*meResp, error) {
		raw := strings.TrimSpace(input.Authorization)
		if strings.HasPrefix(strings.ToLower(raw), "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		p, apiErr := svc.VerifyToken(raw)
		if apiErr != nil {
			return nil, apiErr
		}
		var displayName string
		var email *string
		err := pool.QueryRow(ctx, `SELECT display_name, email FROM users WHERE id = $1`, p.UserID).Scan(&displayName, &email)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, httpapi.ErrUnauthorized(httpapi.CodeUnauthenticated, "Account no longer exists")
			}
			return nil, httpapi.ErrInternal()
		}
		resp := &meResp{}
		resp.Body.ID = p.UserID.String()
		resp.Body.Role = p.Role
		if email != nil {
			resp.Body.Email = *email
		}
		resp.Body.DisplayName = displayName
		return resp, nil
	})
	_ = rl // Auth IP limiting is applied in chi route middleware when mounted.
}
