// sweeper.go — ending sessions: expired, without a channel, or whose user no
// longer matches.
package opcua

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"

	"github.com/fgjcarlos/lgb/internal/auth"
)

const (
	sweepInterval    = 2 * time.Second
	stopTimeout      = 5 * time.Second
	userCheckTimeout = 5 * time.Second
)

// drop removes a session and its subscriptions, leaving its channels open.
// Callers hold mu.
func (g *gate) drop(s *session) {
	delete(g.sessions, s.key)
	g.dropSubscriptions(s.inner)
	_, _ = g.up.session.CloseSession(nil, &ua.CloseSessionRequest{
		RequestHeader: &ua.RequestHeader{AuthenticationToken: s.inner},
	}, 0)
}

// end closes the secure channels of a session and drops it. Unless revoked, a
// channel another session is using stays open. The channels go first: that
// fails a send stuck on a client that stopped reading, which removing its
// subscription would otherwise wait for. Callers hold mu.
func (g *gate) end(s *session, revoked bool) {
	for sc := range s.channels {
		if revoked || !g.usedByOther(sc, s) {
			closeChannel(sc)
		}
	}
	g.drop(s)
}

func (g *gate) usedByOther(sc *uasc.SecureChannel, but *session) bool {
	for _, s := range g.sessions {
		if s != but && s.activated && s.sc == sc {
			return true
		}
	}
	return false
}

func (g *gate) sweeper(every time.Duration) {
	defer g.wg.Done()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-ticker.C:
			g.sweep()
		}
	}
}

func (g *gate) sweep() {
	// The database is asked without mu, so a slow one does not stall requests.
	g.mu.Lock()
	users := make(map[*session]Caller)
	for _, s := range g.sessions {
		if s.activated && s.caller.Username != "" {
			users[s] = s.caller
		}
	}
	g.mu.Unlock()

	// One limit for the whole pass, so that a slow database does not hold back
	// the sessions that end for another reason.
	ctx, cancel := context.WithTimeout(g.ctx, userCheckTimeout)
	defer cancel()
	revoked := make(map[*session]Caller)
	var fault error
	for s, caller := range users {
		switch _, err := g.users.SessionUser(ctx, caller.UserID, caller.Stamp); {
		case errors.Is(err, auth.ErrSessionEnded):
			revoked[s] = caller
		case err != nil:
			fault = err // no reason to end a session
		}
	}
	if fault != nil && g.ctx.Err() == nil {
		g.log.Error("opcua: could not check the users of the open sessions", slog.Any("error", fault))
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	now := time.Now()
	for _, s := range g.sessions {
		switch caller, ok := revoked[s]; {
		case ok && caller == s.caller: // unless it was activated again meanwhile
			g.end(s, true)
		case s.checking:
		case !g.up.alive(s.sc) || s.expired(now):
			if s.activated {
				g.end(s, false)
			} else {
				g.drop(s) // no subscriptions, and the channel may serve another
			}
		}
	}
}

// close ends every session and waits for the goroutines of the gate.
func (g *gate) close() {
	g.mu.Lock()
	g.closed = true
	for _, s := range g.sessions {
		g.end(s, true)
	}
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}
