package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
	// SessionID is shared by a login and its refreshes, so signing out ends them all.
	SessionID string `json:"sid,omitempty"`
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
	return s.issue(u.ID, u.Username, u.Role, u.sessionStamp(), rand.Text())
}

// Reissue extends the session behind claims returned by Authenticate. It keeps
// their stamp and session ID, so a password change or a logout in between still
// ends the session.
func (s *TokenService) Reissue(c *Claims) (string, error) {
	return s.issue(c.UserID, c.Username, c.Role, c.Stamp, c.SessionID)
}

// Issue issues a token that is not tied to a stored user.
func (s *TokenService) Issue(userID int64, username string, role Role) (string, error) {
	return s.issue(userID, username, role, "", rand.Text())
}

func (s *TokenService) issue(userID int64, username string, role Role, stamp, sid string) (string, error) {
	now := time.Now()
	claims := Claims{
		UserID:    userID,
		Username:  username,
		Role:      role,
		Stamp:     stamp,
		SessionID: sid,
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
	if claims.SessionID == "" {
		// Issued before session IDs: identify it by its digest. The signature is
		// left out because its base64 text can be altered and still verify.
		sum := sha256.Sum256([]byte(tokenStr[:strings.LastIndexByte(tokenStr, '.')]))
		claims.SessionID = hex.EncodeToString(sum[:])
	}
	return claims, nil
}

// Authenticate validates a token and checks it against the live user, so a
// deleted user, a changed password, ended sessions or a logout take effect at
// once. The returned claims carry the user's current name and role, not the
// ones in the token.
//
// ErrTokenInvalid and ErrTokenExpired mean the session is over; any other error
// means the user could not be checked. A nil store skips the check.
func (s *TokenService) Authenticate(ctx context.Context, users *UserStore, tokenStr string) (*Claims, error) {
	claims, err := s.Validate(tokenStr)
	if err != nil || users == nil {
		return claims, err
	}
	user, err := users.SessionUser(ctx, claims.UserID, claims.Stamp)
	if errors.Is(err, ErrSessionEnded) {
		return nil, ErrTokenInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("check session user: %w", err)
	}
	revoked, err := users.sessionRevoked(ctx, claims.SessionID)
	if err != nil {
		return nil, fmt.Errorf("check session revocation: %w", err)
	}
	if revoked {
		return nil, ErrTokenInvalid
	}
	claims.Username = user.Username
	claims.Role = user.Role
	return claims, nil
}

// minRevocation is the least time a revocation is kept.
const minRevocation = 90 * 24 * time.Hour

// Revoke ends the session behind claims returned by Authenticate: its token and
// every other one of the same login. A nil store has nowhere to record it.
func (s *TokenService) Revoke(ctx context.Context, users *UserStore, c *Claims) error {
	if users == nil {
		return nil
	}
	// A refresh in flight may still be issuing a token with the full TTL, and an
	// older token of the session may have a longer one, from before the TTL was
	// lowered.
	until := time.Now().Add(max(s.ttl+time.Minute, minRevocation))
	if c.ExpiresAt != nil && c.ExpiresAt.After(until) {
		until = c.ExpiresAt.Time
	}
	return users.revokeSession(ctx, c.SessionID, until)
}

// sessionStamp is a digest of the password hash and the session epoch. bcrypt
// salts every hash, so any password change (even to the same password) yields a
// new stamp, as does EndSessions: both invalidate the tokens issued before.
func (u *User) sessionStamp() string {
	in := "lgb-session:" + u.PasswordHash
	// Epoch 0 stays out, so tokens issued before epochs existed remain valid.
	if u.SessionEpoch != 0 {
		in += ":" + strconv.FormatInt(u.SessionEpoch, 10)
	}
	sum := sha256.Sum256([]byte(in))
	return hex.EncodeToString(sum[:16])
}
