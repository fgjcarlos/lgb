package auth

import (
	"context"
	"crypto/subtle"
	"errors"
)

// ErrSessionEnded means the user a session was opened for is gone, changed the
// password or had their sessions ended.
var ErrSessionEnded = errors.New("session ended")

// SessionStamp changes with the password and with EndSessions. A session keeps
// the stamp it was opened with and hands it to SessionUser.
func (u *User) SessionStamp() string { return u.sessionStamp() }

// SessionUser returns the user, as they are now, behind a session opened with
// stamp. It returns ErrSessionEnded when the session is over; any other error
// means the user could not be checked.
func (s *UserStore) SessionUser(ctx context.Context, id int64, stamp string) (*User, error) {
	user, err := s.GetByID(ctx, id)
	if errors.Is(err, ErrUserNotFound) {
		return nil, ErrSessionEnded
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(stamp), []byte(user.sessionStamp())) != 1 {
		return nil, ErrSessionEnded
	}
	return user, nil
}
