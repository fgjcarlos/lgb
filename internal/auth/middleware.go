package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type contextKey int

const claimsKey contextKey = 1

func ClaimsFromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(claimsKey).(*Claims)
	return c, ok
}

// WithClaims returns a copy of ctx that carries the provided claims. It is
// the symmetric counterpart to ClaimsFromContext and exists so tests (and
// any future tooling) can attach claims without going through the full
// Middleware chain. The unexported claimsKey is shared with Middleware so
// the value is observable via ClaimsFromContext downstream. Fix for #78.
func WithClaims(ctx context.Context, claims *Claims) context.Context {
	return context.WithValue(ctx, claimsKey, claims)
}

// writeError answers with the API error envelope documented in openapi.yaml.
func writeError(w http.ResponseWriter, status int, code, message string) {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	body.Error.Code, body.Error.Message = code, message
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Middleware rejects requests without a live session (see
// TokenService.Authenticate) and puts the claims in the request context.
// users may be nil, in which case only the token itself is checked. onFault runs
// before the 500 answered when the session cannot be checked.
func Middleware(ts *TokenService, users *UserStore, onFault ...func(http.ResponseWriter, error)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := ExtractToken(r)
			if token == "" {
				writeError(w, http.StatusUnauthorized, "unauthorized", "missing authorization token")
				return
			}
			claims, err := ts.Authenticate(r.Context(), users, token)
			if errors.Is(err, ErrTokenInvalid) || errors.Is(err, ErrTokenExpired) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session")
				return
			}
			if err != nil {
				// Not a 401: a store fault must not sign the user out.
				for _, f := range onFault {
					f(w, err)
				}
				writeError(w, http.StatusInternalServerError, "internal_error", "could not verify session")
				return
			}
			ctx := context.WithValue(r.Context(), claimsKey, claims)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func RequireRole(roles ...Role) func(http.Handler) http.Handler {
	allowed := make(map[Role]bool, len(roles))
	for _, r := range roles {
		allowed[r] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := ClaimsFromContext(r.Context())
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized", "missing authorization token")
				return
			}
			if !allowed[claims.Role] {
				writeError(w, http.StatusForbidden, "forbidden", "your role does not allow this action")
				return
			}
			next.ServeHTTP(w, r.WithContext(r.Context()))
		})
	}
}

// BearerToken extracts a JWT from the Authorization header.
// It accepts only the "Bearer <token>" form — query-parameter tokens are
// rejected to comply with R71-1 (no credential transport via URL).
// Returns an empty string when the header is absent or malformed.
func BearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return auth[7:]
	}
	return ""
}

// CookieToken extracts a JWT from the session cookie set by
// server.handleLogin. Returns "" when the cookie is absent. The middleware
// accepts either transport so existing tooling (CLI, tests) that uses
// Authorization: Bearer keeps working without change. Fix for #78.
func CookieToken(r *http.Request) string {
	c, err := r.Cookie("lgb_session")
	if err != nil {
		return ""
	}
	return c.Value
}

// ExtractToken returns the bearer token from any supported transport:
// Authorization: Bearer header first, then the lgb_session cookie. The
// cookie path lets browser sessions ride on HttpOnly without changing the
// server-side validate contract. Fix for #78.
func ExtractToken(r *http.Request) string {
	if t := BearerToken(r); t != "" {
		return t
	}
	return CookieToken(r)
}
