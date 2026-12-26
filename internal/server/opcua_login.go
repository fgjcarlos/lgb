package server

import (
	"context"
	"errors"

	"github.com/fgjcarlos/lgb/internal/auth"
)

var errLoginRefused = errors.New("login refused")

// LoginOPCUA checks the password of an OPC UA client at addr. It shares the
// rate limit, lockout and audit events of the HTTP login.
func (s *Server) LoginOPCUA(ctx context.Context, username, password, addr string) (*auth.User, error) {
	if s.userStore == nil {
		return nil, errLoginRefused
	}
	if s.loginLimiter.allowIP(loginIPKey(addr)) > 0 {
		// The client only sees a refusal, like for a wrong password.
		s.log.Warn("too many login attempts from this address", "component", "opcua", "addr", addr)
		return nil, errLoginRefused
	}
	// The same bound the HTTP login puts on its body.
	if username == "" || password == "" || len(username)+len(password) > 4<<10 {
		return nil, errLoginRefused
	}
	user, wait, err := s.checkLogin(ctx, addr, username, password, "opcua")
	if wait > 0 {
		return nil, errLoginRefused
	}
	if err != nil {
		return nil, err
	}
	if s.auditLog != nil {
		_ = s.auditLog.Log(auth.AuditEvent{
			Action:   "login",
			Username: user.Username,
			Detail:   loginDetail("", "opcua"),
			IP:       addr,
		})
	}
	return user, nil
}

// SessionUser implements the recheck of open OPC UA sessions, see
// auth.UserStore.SessionUser.
func (s *Server) SessionUser(ctx context.Context, id int64, stamp string) (*auth.User, error) {
	if s.userStore == nil {
		return nil, errLoginRefused
	}
	return s.userStore.SessionUser(ctx, id, stamp)
}
