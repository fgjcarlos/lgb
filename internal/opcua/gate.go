// gate.go — the session gate in front of every gopcua service.
//
// gopcua v0.9.5 does not require an activated session, nor bind one to its
// channel or check who it is. The gateway therefore registers its own handler
// for each request type before the server starts, keeps its own session table,
// and only lets a request reach gopcua for a live, activated session on the
// secure channel it belongs to. Discovery stays open. gopcua itself refuses a
// channel without the configured security.
package opcua

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"log/slog"
	"sync"
	"time"

	"github.com/gopcua/opcua/id"
	opcserver "github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

// session is one entry of the session table.
type session struct {
	key   string     // the authentication token the client holds
	inner *ua.NodeID // gopcua's own token, never sent to the client

	sc         *uasc.SecureChannel
	channels   map[*uasc.SecureChannel]bool // every channel it was used on
	nonce      []byte                       // the last server nonce sent
	clientCert []byte                       // its owner signs activations with it
	timeout    time.Duration
	lastUse    time.Time

	activated bool
	checking  bool   // a password check is running
	caller    Caller // without a username for an anonymous session
}

func (s *session) expired(now time.Time) bool { return now.Sub(s.lastUse) > s.timeout }

// gate owns the sessions of one gopcua server.
type gate struct {
	srv            *opcserver.Server
	up             *upstream
	mode           ua.MessageSecurityMode
	key            *rsa.PrivateKey // decrypts passwords; nil without security
	allowAnonymous bool
	users          Users // nil refuses every username
	log            *slog.Logger

	// ctx is cancelled by close; wg tracks the sweeper and the password checks.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// mu guards the sessions. It is held while gopcua handles a session or
	// subscription request, so a session cannot end under it.
	mu       sync.Mutex
	sessions map[string]*session
	closed   bool
}

// openServices are the discovery requests, answered to anyone.
var openServices = []uint16{
	id.FindServersRequest_Encoding_DefaultBinary,
	id.FindServersOnNetworkRequest_Encoding_DefaultBinary,
	id.GetEndpointsRequest_Encoding_DefaultBinary,
	id.RegisterServerRequest_Encoding_DefaultBinary,
	id.RegisterServer2Request_Encoding_DefaultBinary,
}

// handlers returns the gated handler of every other request type gopcua
// registers, and GetEndpoints. write serves the Write service.
func (g *gate) handlers(write opcserver.Handler) map[uint16]opcserver.Handler {
	h := map[uint16]opcserver.Handler{
		id.GetEndpointsRequest_Encoding_DefaultBinary:    g.getEndpoints,
		id.CreateSessionRequest_Encoding_DefaultBinary:   g.createSession,
		id.ActivateSessionRequest_Encoding_DefaultBinary: g.activateSession,
		id.CloseSessionRequest_Encoding_DefaultBinary:    g.closeSession,

		id.ReadRequest_Encoding_DefaultBinary:            g.admitted(g.up.attribute.Read),
		id.BrowseRequest_Encoding_DefaultBinary:          g.admitted(g.up.view.Browse),
		id.BrowseNextRequest_Encoding_DefaultBinary:      g.admitted(g.up.view.BrowseNext),
		id.RegisterNodesRequest_Encoding_DefaultBinary:   g.admitted(g.up.view.RegisterNodes),
		id.UnregisterNodesRequest_Encoding_DefaultBinary: g.admitted(g.up.view.UnregisterNodes),
		id.WriteRequest_Encoding_DefaultBinary:           write,
	}

	// The subscription services only exist once the server has started, so
	// they are looked up per request.
	subscriptions := func() *opcserver.SubscriptionService { return g.srv.SubscriptionService }
	items := func() *opcserver.MonitoredItemService { return g.srv.MonitoredItemService }
	for typeID, next := range map[uint16]opcserver.Handler{
		id.CreateSubscriptionRequest_Encoding_DefaultBinary: g.createSubscription,
		id.PublishRequest_Encoding_DefaultBinary: func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
			return subscriptions().Publish(sc, r, reqID)
		},
		id.DeleteSubscriptionsRequest_Encoding_DefaultBinary: func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
			return subscriptions().DeleteSubscriptions(sc, r, reqID)
		},
		id.CreateMonitoredItemsRequest_Encoding_DefaultBinary: g.createMonitoredItems,
		id.SetMonitoringModeRequest_Encoding_DefaultBinary: func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
			return items().SetMonitoringMode(sc, r, reqID)
		},
		id.DeleteMonitoredItemsRequest_Encoding_DefaultBinary: func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
			return items().DeleteMonitoredItems(sc, r, reqID)
		},
	} {
		h[typeID] = g.locked(next)
	}

	// gopcua implements none of these either.
	unsupported := g.admitted(func(*uasc.SecureChannel, ua.Request, uint32) (ua.Response, error) {
		return nil, ua.StatusBadServiceUnsupported
	})
	for _, typeID := range []uint16{
		id.CancelRequest_Encoding_DefaultBinary,
		id.AddNodesRequest_Encoding_DefaultBinary,
		id.AddReferencesRequest_Encoding_DefaultBinary,
		id.DeleteNodesRequest_Encoding_DefaultBinary,
		id.DeleteReferencesRequest_Encoding_DefaultBinary,
		id.TranslateBrowsePathsToNodeIDsRequest_Encoding_DefaultBinary,
		id.QueryFirstRequest_Encoding_DefaultBinary,
		id.QueryNextRequest_Encoding_DefaultBinary,
		id.HistoryReadRequest_Encoding_DefaultBinary,
		id.HistoryUpdateRequest_Encoding_DefaultBinary,
		id.CallRequest_Encoding_DefaultBinary,
		id.ModifySubscriptionRequest_Encoding_DefaultBinary,
		id.SetPublishingModeRequest_Encoding_DefaultBinary,
		id.RepublishRequest_Encoding_DefaultBinary,
		id.TransferSubscriptionsRequest_Encoding_DefaultBinary,
		id.ModifyMonitoredItemsRequest_Encoding_DefaultBinary,
		id.SetTriggeringRequest_Encoding_DefaultBinary,
	} {
		h[typeID] = unsupported
	}
	return h
}

// authorize returns the live, activated session hdr names on sc and rewrites
// hdr with the token gopcua knows it by. Callers hold mu.
func (g *gate) authorize(sc *uasc.SecureChannel, hdr *ua.RequestHeader) (*session, error) {
	s, err := g.find(hdr)
	if err != nil {
		return nil, err
	}
	if !s.activated {
		return nil, ua.StatusBadSessionNotActivated
	}
	if s.sc != sc {
		return nil, ua.StatusBadSecureChannelIDInvalid
	}
	s.lastUse = time.Now()
	hdr.AuthenticationToken = s.inner
	return s, nil
}

// find returns the live session hdr names. Callers hold mu.
func (g *gate) find(hdr *ua.RequestHeader) (*session, error) {
	if g.closed {
		return nil, ua.StatusBadServerHalted
	}
	if hdr == nil || hdr.AuthenticationToken == nil {
		return nil, ua.StatusBadSessionIDInvalid
	}
	s := g.sessions[hdr.AuthenticationToken.String()]
	if s == nil {
		return nil, ua.StatusBadSessionIDInvalid
	}
	if !s.checking && s.expired(time.Now()) {
		g.drop(s)
		return nil, ua.StatusBadSessionIDInvalid
	}
	return s, nil
}

// admit authorizes a request that does not touch the session and returns who
// sent it.
func (g *gate) admit(sc *uasc.SecureChannel, r ua.Request) (Caller, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s, err := g.authorize(sc, r.Header())
	if err != nil {
		return Caller{}, err
	}
	caller := s.caller
	caller.IP = sc.RemoteAddr().String()
	return caller, nil
}

// admitted runs next for an authorized request.
func (g *gate) admitted(next opcserver.Handler) opcserver.Handler {
	return func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
		if _, err := g.admit(sc, r); err != nil {
			return nil, err
		}
		return next(sc, r, reqID)
	}
}

// locked is admitted with mu held while next runs, so that a session cannot
// end while gopcua creates something under it.
func (g *gate) locked(next opcserver.Handler) opcserver.Handler {
	return func(sc *uasc.SecureChannel, r ua.Request, reqID uint32) (ua.Response, error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if _, err := g.authorize(sc, r.Header()); err != nil {
			return nil, err
		}
		return next(sc, r, reqID)
	}
}

// newToken is the authentication token of a new session. gopcua's own is 31
// bits of math/rand, and it routes a request by the channel id the message
// claims rather than the connection it came from: the token is all that binds
// a request to its channel, so it must be unguessable.
func newToken() *ua.NodeID {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return ua.NewByteStringNodeID(0, b)
}

func responseHeader(handle uint32, status ua.StatusCode) *ua.ResponseHeader {
	return &ua.ResponseHeader{
		Timestamp:          time.Now(),
		RequestHandle:      handle,
		ServiceResult:      status,
		ServiceDiagnostics: &ua.DiagnosticInfo{},
		StringTable:        []string{},
		AdditionalHeader:   ua.NewExtensionObject(nil),
	}
}
