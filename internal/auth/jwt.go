package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var (
	ErrTokenExpired = errors.New("token expired")
	ErrTokenInvalid = errors.New("token invalid")
)

type Role string

const (
	RoleAdmin    Role = "admin"
	RoleOperator Role = "operator"
	RoleViewer   Role = "viewer"
)

func (r Role) Valid() bool {
	switch r {
	case RoleAdmin, RoleOperator, RoleViewer:
		return true
	}
	return false
}

type Claims struct {
	UserID   int64  `json:"uid"`
	Username string `json:"sub"`
	Role     Role   `json:"role"`
	// Stamp ties the token to the password it was issued under (see sessionStamp).
	Stamp string `json:"stp,omitempty"`
	jwt.RegisteredClaims
}

type TokenService struct {
	secret []byte
	ttl    time.Duration
}

func NewTokenService(secret string, ttl time.Duration) *TokenService {
	return &TokenService{secret: []byte(secret), ttl: ttl}
}

// IssueFor issues a session token for a stored user. Only these tokens pass
// Authenticate when a user store is configured.
func (s *TokenService) IssueFor(u *User) (string, error) {
	return s.issue(u.ID, u.Username, u.Role, u.sessionStamp())
}

// Reissue extends the session behind claims returned by Authenticate. It keeps
// their stamp, so a password change in between still ends the session.
func (s *TokenService) Reissue(c *Claims) (string, error) {
	return s.issue(c.UserID, c.Username, c.Role, c.Stamp)
}

// Issue issues a token that is not tied to a stored user.
func (s *TokenService) Issue(userID int64, username string, role Role) (string, error) {
	return s.issue(userID, username, role, "")
}

func (s *TokenService) issue(userID int64, username string, role Role, stamp string) (string, error) {
	now := time.Now()
	claims := Claims{
		UserID:   userID,
		Username: username,
		Role:     role,
		Stamp:    stamp,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.ttl)),
			Issuer:    "lgb",
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(s.secret)
}

func (s *TokenService) Validate(tokenStr string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenStr, &Claims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, ErrTokenInvalid
		}
		return s.secret, nil
	})
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, ErrTokenExpired
		}
		return nil, ErrTokenInvalid
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, ErrTokenInvalid
	}
	return claims, nil
}

// Authenticate validates a token and checks it against the live user, so a
// deleted user or a changed password ends the session at once. The returned
// claims carry the user's current name and role, not the ones in the token.
//
// ErrTokenInvalid and ErrTokenExpired mean the session is over; any other error
// means the user could not be checked. A nil store skips the check.
func (s *TokenService) Authenticate(ctx context.Context, users *UserStore, tokenStr string) (*Claims, error) {
	claims, err := s.Validate(tokenStr)
	if err != nil || users == nil {
		return claims, err
	}
	user, err := users.GetByID(ctx, claims.UserID)
	if errors.Is(err, ErrUserNotFound) {
		return nil, ErrTokenInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("check session user: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(claims.Stamp), []byte(user.sessionStamp())) != 1 {
		return nil, ErrTokenInvalid
	}
	claims.Username = user.Username
	claims.Role = user.Role
	return claims, nil
}

// sessionStamp is a digest of the password hash. bcrypt salts every hash, so any
// password change (even to the same password) yields a new stamp and invalidates
// the tokens issued before it, without a session table.
func (u *User) sessionStamp() string {
	sum := sha256.Sum256([]byte("lgb-session:" + u.PasswordHash))
	return hex.EncodeToString(sum[:16])
}
