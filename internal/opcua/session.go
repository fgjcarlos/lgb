// session.go — the Session service set: CreateSession, ActivateSession and
// CloseSession.
package opcua

import (
	"log/slog"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/gopcua/opcua/uasc"
)

const (
	maxPendingSessions = 100 // created but not activated
	maxActiveSessions  = 500
	// Anonymous clients cannot take the last places from the users.
	maxAnonymousSessions = 400
)

// full reports whether no session but s may be activated, nor made anonymous
// if anonymous is set. s may be nil. Callers hold mu.
func (g *gate) full(s *session, anonymous bool) bool {
	active, unnamed := 0, 0
	for _, other := range g.sessions {
		if other == s || !other.activated {
			continue
		}
		active++
		if other.caller.Username == "" {
			unnamed++
		}
	}
	return active >= maxActiveSessions || anonymous && unnamed >= maxAnonymousSessions
}

// usableCertificate keeps out the client certificates CreateSession fails on:
// gopcua keeps the session it made before failing, for good.
func usableCertificate(der []byte) bool {
	key, err := uapolicy.PublicKey(der)
	return err == nil && key.Size() >= 256 && key.Size() <= 512
}

// makeRoom frees a slot for one more session waiting for activation, dropping
// the oldest one so that a flood of them cannot lock new clients out.
func (g *gate) makeRoom() bool {
	var oldest *session
	pending := 0
	for _, s := range g.sessions {
		if s.activated {
			continue
		}
		pending++
		if !s.checking && (oldest == nil || s.lastUse.Before(oldest.lastUse)) {
			oldest = s
		}
	}
	if pending < maxPendingSessions {
		return true
	}
	if oldest == nil {
		return false
	}
	g.drop(oldest)
	return true
}

func (g *gate) createSession(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	req, ok := r.(*ua.CreateSessionRequest)
	if !ok {
		return nil, ua.StatusBadRequestTypeInvalid
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, ua.StatusBadServerHalted
	}
	if g.mode != ua.MessageSecurityModeNone && !usableCertificate(req.ClientCertificate) {
		return nil, ua.StatusBadCertificateInvalid
	}
	if g.full(nil, false) || !g.makeRoom() {
		return nil, ua.StatusBadTooManySessions
	}

	resp, err := g.up.session.CreateSession(sc, r, reqID)
	created, ok := resp.(*ua.CreateSessionResponse)
	if err != nil || !ok {
		return resp, err
	}
	token := newToken()
	g.sessions[token.String()] = &session{
		key:        token.String(),
		inner:      created.AuthenticationToken,
		sc:         sc,
		channels:   map[*uasc.SecureChannel]bool{sc: true},
		nonce:      created.ServerNonce,
		clientCert: req.ClientCertificate,
		timeout:    time.Duration(created.RevisedSessionTimeout) * time.Millisecond,
		lastUse:    time.Now(),
	}
	created.AuthenticationToken = token
	created.ServerEndpoints = g.endpointsAt(req.EndpointURL) // clients compare them with the discovered ones
	return created, nil
}

// bind completes an activation. Callers hold mu.
func (g *gate) bind(s *session, sc *uasc.SecureChannel, caller Caller, nonce []byte) {
	s.sc = sc
	s.channels[sc] = true
	s.caller = caller
	s.nonce = nonce
	s.activated = true
	s.lastUse = time.Now()
}

// activateSession sets who the session is from the identity token of this
// request, whoever it was before; a refused one leaves the session as it was.
// A password check takes too long for the one goroutine gopcua serves every
// client on, so it answers later.
func (g *gate) activateSession(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
	req, ok := r.(*ua.ActivateSessionRequest)
	if !ok {
		return nil, ua.StatusBadRequestTypeInvalid
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, ua.StatusBadServerHalted
	}
	s, err := g.find(req.RequestHeader)
	if err != nil {
		return nil, err
	}
	// Only an activated session may move to another channel.
	if !s.activated && s.sc != sc {
		return nil, ua.StatusBadSecureChannelIDInvalid
	}
	if s.checking {
		return nil, ua.StatusBadTooManyOperations
	}
	login, err := g.identity(req.UserIdentityToken)
	if err != nil {
		return nil, err
	}

	if g.full(s, login == nil) {
		return nil, ua.StatusBadTooManySessions
	}
	req.RequestHeader.AuthenticationToken = s.inner
	if login == nil {
		return g.complete(s, sc, req, reqID, Caller{})
	}

	// No password is looked at for a signature gopcua would refuse. gopcua
	// itself is only told once the password is good: it rotates the nonce.
	if sc.VerifySessionSignature(s.clientCert, s.nonce, req.ClientSignature.Signature) != nil {
		return nil, ua.StatusBadSecurityChecksFailed
	}
	s.checking = true
	s.lastUse = time.Now()
	g.wg.Add(1)
	go g.checkPassword(s, s.nonce, login, sc, req, reqID)
	return nil, nil
}

// complete lets gopcua verify the signature over the last nonce and, if it
// does, moves the session to sc as caller. Callers hold mu.
func (g *gate) complete(s *session, sc *uasc.SecureChannel, req *ua.ActivateSessionRequest, reqID uint32, caller Caller) (ua.Response, error) {
	resp, err := g.up.session.ActivateSession(sc, req, reqID)
	activated, ok := resp.(*ua.ActivateSessionResponse)
	if err != nil || !ok {
		return resp, err
	}
	g.bind(s, sc, caller, activated.ServerNonce)
	return activated, nil
}

// checkPassword runs off the request goroutine and answers the ActivateSession
// that started it.
func (g *gate) checkPassword(s *session, nonce []byte, login *ua.UserNameIdentityToken,
	sc *uasc.SecureChannel, req *ua.ActivateSessionRequest, reqID uint32,
) {
	defer g.wg.Done()

	caller, err := g.login(login, nonce, sc)

	var reply ua.Response
	g.mu.Lock()
	s.checking = false
	switch {
	case g.closed:
		g.mu.Unlock()
		return
	case g.sessions[s.key] != s: // closed or ended meanwhile: never revive it
		err = ua.StatusBadSessionIDInvalid
	case err != nil:
		err = ua.StatusBadUserAccessDenied
	case g.full(s, false):
		err = ua.StatusBadTooManySessions
	default:
		reply, err = g.complete(s, sc, req, reqID, caller)
	}
	g.mu.Unlock()
	if err != nil {
		status, ok := err.(ua.StatusCode)
		if !ok {
			status = ua.StatusBadUnexpectedError
		}
		reply = &ua.ServiceFault{ResponseHeader: responseHeader(req.RequestHeader.RequestHandle, status)}
	}

	// close waits for wg before the server is closed.
	if err := sc.SendResponseWithContext(g.ctx, reqID, reply); err != nil {
		g.log.Debug("opcua: could not answer ActivateSession", slog.Any("error", err))
	}
}

func (g *gate) closeSession(sc *uasc.SecureChannel, r ua.Request, _ uint32) (ua.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s, err := g.authorize(sc, r.Header())
	if err != nil {
		return nil, err
	}
	// There is no TransferSubscriptions, so they go with the session whatever
	// the request asks for.
	g.drop(s)
	return &ua.CloseSessionResponse{ResponseHeader: responseHeader(r.Header().RequestHandle, ua.StatusOK)}, nil
}
