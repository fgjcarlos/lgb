// gate_test.go — the session gate: what gopcua does not enforce.
package opcua

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math"
	"math/big"
	"reflect"
	"slices"
	"testing"
	"time"

	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	opcserver "github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
)

// sessionRequests is one of every request type that needs a session.
func (h *harness) sessionRequests() []ua.Request {
	node := h.node("Feed.Rate")
	return []ua.Request{
		readRequest(node), browseRequest(), writeRequest(node, 3.5),
		&ua.CancelRequest{}, &ua.CloseSessionRequest{},
		&ua.AddNodesRequest{}, &ua.AddReferencesRequest{}, &ua.DeleteNodesRequest{}, &ua.DeleteReferencesRequest{},
		&ua.BrowseNextRequest{}, &ua.TranslateBrowsePathsToNodeIDsRequest{},
		&ua.RegisterNodesRequest{}, &ua.UnregisterNodesRequest{},
		&ua.QueryFirstRequest{View: &ua.ViewDescription{ViewID: ua.NewTwoByteNodeID(0)}, Filter: &ua.ContentFilter{}},
		&ua.QueryNextRequest{}, &ua.HistoryReadRequest{}, &ua.HistoryUpdateRequest{}, &ua.CallRequest{},
		&ua.CreateSubscriptionRequest{}, &ua.ModifySubscriptionRequest{}, &ua.SetPublishingModeRequest{},
		&ua.PublishRequest{}, &ua.RepublishRequest{}, &ua.TransferSubscriptionsRequest{},
		&ua.DeleteSubscriptionsRequest{SubscriptionIDs: []uint32{1}},
		&ua.CreateMonitoredItemsRequest{SubscriptionID: 1}, &ua.ModifyMonitoredItemsRequest{},
		&ua.SetMonitoringModeRequest{MonitoredItemIDs: []uint32{1}}, &ua.SetTriggeringRequest{},
		&ua.DeleteMonitoredItemsRequest{MonitoredItemIDs: []uint32{1}},
	}
}

// Every request type gopcua registers is either refused without a session or
// deliberately open.
func TestGate_CoversEveryRegisteredService(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})

	registered, err := field[map[uint16]opcserver.Handler](reflect.ValueOf(h.srv.gate.srv), "handlers")
	if err != nil {
		t.Fatal(err)
	}
	covered := slices.Clone(openServices)
	covered = append(covered,
		id.CreateSessionRequest_Encoding_DefaultBinary, id.ActivateSessionRequest_Encoding_DefaultBinary)
	for _, req := range h.sessionRequests() {
		covered = append(covered, ua.ServiceTypeID(req))
	}
	for typeID := range *registered {
		if !slices.Contains(covered, typeID) {
			t.Errorf("request type %d is registered but neither tested as gated nor open", typeID)
		}
	}
}

// Findings (a) and (f): no service checks the session, and some dereference a
// nil one.
func TestGate_RefusesEveryServiceWithoutAnActivatedSession(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	bystander := h.mustConnect("")

	cl := h.dial()
	pending := h.createSession(cl, time.Minute)
	tokens := []struct {
		name  string
		token *ua.NodeID
		want  ua.StatusCode
	}{
		{"no token", nil, ua.StatusBadSessionIDInvalid},
		{"invented token", ua.NewNumericNodeID(0, 12345), ua.StatusBadSessionIDInvalid},
		{"session not activated", pending.token, ua.StatusBadSessionNotActivated},
	}
	for _, tc := range tokens {
		for _, req := range h.sessionRequests() {
			_, err := send(t, cl, tc.token, req)
			wantStatus(t, tc.name+": "+reflect.TypeOf(req).Elem().Name(), err, tc.want)
		}
	}
	_, err := send(t, cl, nil, pending.activateRequest(anonymousToken()))
	wantStatus(t, "activate without token", err, ua.StatusBadSessionIDInvalid)

	if h.writer.count() != 0 {
		t.Errorf("a refused write reached the PLC %d times", h.writer.count())
	}
	if h.subscriptions() != 0 {
		t.Errorf("a refused request left %d subscriptions", h.subscriptions())
	}
	// The process survived and still serves others.
	h.canRead(bystander)
}

// Discovery stays open.
func TestGate_DiscoveryIsOpen(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt"})
	cl := h.dial(h.options(modeNone, "", "")...)
	resp, err := send(t, cl, nil, &ua.GetEndpointsRequest{EndpointURL: h.endpoint})
	if err != nil {
		t.Fatalf("GetEndpoints on a None channel: %v", err)
	}
	eps := resp.(*ua.GetEndpointsResponse).Endpoints
	if len(eps) != 1 || eps[0].SecurityMode != modeSE {
		t.Fatalf("endpoints = %+v", eps)
	}
	var types []ua.UserTokenType
	for _, tok := range eps[0].UserIdentityTokens {
		types = append(types, tok.TokenType)
	}
	if !slices.Equal(types, []ua.UserTokenType{ua.UserTokenTypeUserName}) {
		t.Errorf("advertised identity tokens = %v, want username only", types)
	}
}

// A server on 0.0.0.0 or behind a published port is reached at another URL than
// the configured one: discovery and CreateSession must answer with the client's.
func TestGate_EndpointsAtTheClientURL(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true})
	cl := h.dial(h.options(modeNone, "", "")...)
	const reached = "opc.tcp://gateway.plant.example:14840"
	for asked, want := range map[string]string{reached: reached, "": h.endpoint, "http://other": h.endpoint} {
		resp, err := send(t, cl, nil, &ua.GetEndpointsRequest{EndpointURL: asked})
		if err != nil {
			t.Fatalf("GetEndpoints(%q): %v", asked, err)
		}
		eps := resp.(*ua.GetEndpointsResponse).Endpoints
		if len(eps) != 1 || eps[0].EndpointURL != want || len(eps[0].ServerCertificate) == 0 {
			t.Errorf("GetEndpoints(%q) = %+v, want one endpoint at %s", asked, eps, want)
		}
	}

	secured := h.dial(h.options(modeSE, "", "")...)
	resp, err := send(t, secured, nil, createSessionRequest(reached, h.ident.der, time.Minute))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	eps := resp.(*ua.CreateSessionResponse).ServerEndpoints
	if len(eps) != 1 || eps[0].EndpointURL != reached {
		t.Errorf("CreateSession endpoints = %+v, want one at %s", eps, reached)
	}
}

// Finding (c): a client chose the security of its channel. A None channel to a
// secured server is left for discovery, and any other weaker or different one
// cannot be opened.
func TestGate_ChannelMustHaveTheConfiguredSecurity(t *testing.T) {
	t.Parallel()
	for mode, other := range map[string]ua.MessageSecurityMode{"Sign": modeSE, "SignAndEncrypt": modeSign} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := startHarness(t, harnessOptions{mode: mode, anonymous: true})

			cl := h.dial(h.options(modeNone, "", "")...)
			for _, req := range []ua.Request{
				createSessionRequest(h.endpoint, h.ident.der, time.Minute),
				&ua.ActivateSessionRequest{ClientSignature: &ua.SignatureData{}, UserTokenSignature: &ua.SignatureData{}},
				readRequest(h.node("Feed.Rate")),
			} {
				_, err := send(t, cl, nil, req)
				wantStatus(t, "None: "+reflect.TypeOf(req).Elem().Name(), err, ua.StatusBadSecurityModeInsufficient)
			}

			weaker := *h.ep
			weaker.SecurityPolicyURI = ua.SecurityPolicyURIBasic256
			refused := map[string]struct {
				opts []gopcua.Option
				want ua.StatusCode
			}{
				"another mode": {h.options(other, "", ""), ua.StatusBadSecurityModeRejected},
				"Basic256": {[]gopcua.Option{
					gopcua.Certificate(h.ident.der), gopcua.PrivateKey(h.ident.key),
					gopcua.SecurityFromEndpoint(&weaker, ua.UserTokenTypeAnonymous), gopcua.AutoReconnect(false),
				}, ua.StatusBadSecurityPolicyRejected},
			}
			for name, tc := range refused {
				err := h.newClient(tc.opts...).Dial(testContext(t))
				// The server sends the status and hangs up. When both have
				// arrived, gopcua's client reports either one at random.
				for i := 0; i < 20 && errors.Is(err, io.EOF); i++ {
					err = h.newClient(tc.opts...).Dial(testContext(t))
				}
				wantStatus(t, name+": Dial", err, tc.want)
			}

			if n := h.sessions(); n != 0 {
				t.Errorf("%d sessions were created", n)
			}
			h.canRead(h.mustConnect(""))
		})
	}
}

// gopcua fails CreateSession half way through on a certificate it cannot use,
// and keeps the session it had already made.
func TestGate_NonRSAClientCertificateIsRefused(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true})
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ec"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(crand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cl := h.dial()
	for name, cert := range map[string][]byte{"ECDSA": der, "garbage": []byte("not a certificate"), "none": nil} {
		_, err := send(t, cl, nil, createSessionRequest(h.endpoint, cert, time.Minute))
		wantStatus(t, name, err, ua.StatusBadCertificateInvalid)
	}
	h.canRead(h.mustConnect(""))
}

// Finding (e): a session is bound to its channel, and only its own client can
// move it.
func TestSession_BoundToItsChannel(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true})
	first, second := h.dial(), h.dial()
	s := h.createSession(first, time.Minute)

	// The first activation belongs to the channel that created the session.
	moved := *s
	moved.cl = second
	wantStatus(t, "first activation elsewhere", moved.activate(anonymousToken()), ua.StatusBadSecureChannelIDInvalid)
	if err := s.activate(anonymousToken()); err != nil {
		t.Fatalf("activate: %v", err)
	}

	for _, req := range []ua.Request{readRequest(h.node("Feed.Rate")), &ua.CloseSessionRequest{}} {
		_, err := send(t, second, s.token, req)
		wantStatus(t, "from another channel", err, ua.StatusBadSecureChannelIDInvalid)
	}

	// Another client certificate cannot sign for it.
	stranger := newClientIdentity(t)
	thief := h.dial(append(h.options(modeSE, "", ""),
		gopcua.Certificate(stranger.der), gopcua.PrivateKey(stranger.key))...)
	stolen := *s
	stolen.cl = thief
	wantStatus(t, "activation by a stranger", stolen.activate(anonymousToken()), ua.StatusBadSecurityChecksFailed)

	// The same client moves it.
	moved.nonce = s.nonce
	if err := moved.activate(anonymousToken()); err != nil {
		t.Fatalf("reactivate on a new channel: %v", err)
	}
	if _, err := moved.send(readRequest(h.node("Feed.Rate"))); err != nil {
		t.Errorf("read on the new channel: %v", err)
	}
	_, err := s.send(readRequest(h.node("Feed.Rate")))
	wantStatus(t, "read on the old channel", err, ua.StatusBadSecureChannelIDInvalid)
}

// The gopcua client recovers on its own after losing its connection.
func TestSession_ClientReconnects(t *testing.T) {
	t.Parallel()
	for name, user := range map[string]string{"anonymous": "", "user": fixtureOperator} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true})
			password := ""
			if user != "" {
				password = fixtureSecret
			}
			cl := h.newClient(append(h.options(modeSE, user, password),
				gopcua.AutoReconnect(true), gopcua.ReconnectInterval(50*time.Millisecond))...)
			if err := cl.Connect(testContext(t)); err != nil {
				t.Fatalf("connect: %v", err)
			}
			h.canRead(cl)
			old := cl.SecureChannel()
			h.srv.gate.mu.Lock()
			for _, s := range h.srv.gate.sessions {
				closeChannel(s.sc)
			}
			h.srv.gate.mu.Unlock()

			eventually(t, "the client to read on a new channel", func() bool {
				if sc := cl.SecureChannel(); sc == nil || sc == old || cl.State() != gopcua.Connected {
					return false
				}
				_, err := cl.Read(testContext(t), readRequest(h.node("Feed.Rate")))
				return err == nil
			})
		})
	}
}

// The token is not gopcua's guessable one, and gopcua's is worth nothing: its
// server takes the channel id from the message, whatever connection sent it.
func TestSession_TokenIsUnguessable(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	victim := h.activeSession(h.dial())
	if victim.token.Type() != ua.NodeIDTypeByteString || len(victim.token.StringID()) < 40 {
		t.Fatalf("token = %v, want 32 random bytes", victim.token)
	}

	var channelID uint32
	var inner *ua.NodeID
	g := h.srv.gate
	g.mu.Lock()
	s := g.sessions[victim.token.String()]
	inner = s.inner
	g.up.channelsMu.RLock()
	for cid, sc := range *g.up.channels {
		if sc == s.sc {
			channelID = cid
		}
	}
	g.up.channelsMu.RUnlock()
	g.mu.Unlock()

	conn, err := uacp.Dial(testContext(t), h.endpoint)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	// An OpenSecureChannel chunk is decrypted with the sender's keys, but
	// gopcua routes what is inside by the channel id it claims.
	seq := uint32(0)
	inject := func(token *ua.NodeID, value float64) {
		seq++ // gopcua drops a connection that repeats a sequence number
		req := writeRequest(h.node("Feed.Rate"), value)
		req.RequestHeader = &ua.RequestHeader{
			AuthenticationToken: token, Timestamp: time.Now(), AdditionalHeader: ua.NewExtensionObject(nil),
		}
		msg := &uasc.Message{
			MessageHeader: &uasc.MessageHeader{
				Header:                   uasc.NewHeader(uasc.MessageTypeOpenSecureChannel, uasc.ChunkTypeFinal, channelID),
				AsymmetricSecurityHeader: uasc.NewAsymmetricSecurityHeader(ua.SecurityPolicyURINone, nil, nil),
				SequenceHeader:           uasc.NewSequenceHeader(seq, 4000),
			},
			TypeID:  ua.NewFourByteExpandedNodeID(0, id.WriteRequest_Encoding_DefaultBinary),
			Service: req,
		}
		b, err := msg.Encode()
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if _, err := conn.Write(b); err != nil {
			t.Fatalf("inject: %v", err)
		}
	}
	inject(inner, 1)
	inject(victim.token, 2) // the control: the injection itself does arrive

	eventually(t, "the control write", func() bool { return h.writer.count() > 0 })
	if h.writer.count() != 1 {
		t.Fatalf("writes = %d, want only the control", h.writer.count())
	}
	if call, _ := h.writer.last(); call.val != float32(2) {
		t.Errorf("written = %v, want the control value 2", call.val)
	}
}

func TestSession_PendingSessionsAreBounded(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	active := h.activeSession(h.dial())
	cl := h.dial()
	oldest := h.createSession(cl, time.Minute)
	for range maxPendingSessions + 20 {
		h.createSession(cl, time.Minute)
	}
	if n := h.sessions(); n != maxPendingSessions+1 {
		t.Errorf("sessions = %d, want %d pending and 1 active", n, maxPendingSessions)
	}
	wantStatus(t, "evicted session", oldest.activate(anonymousToken()), ua.StatusBadSessionIDInvalid)
	if _, err := active.send(readRequest(h.node("Feed.Rate"))); err != nil {
		t.Errorf("the activated session was evicted: %v", err)
	}
	h.mustConnect("") // new clients still get in
}

// Finding (f): the interval is what a ticker runs at. gopcua's floor is 1 ms,
// the gateway's 50 ms.
func TestSubscription_PublishingIntervalIsClamped(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	s := h.activeSession(h.dial())
	for _, interval := range []float64{0, -1, 0.5, 1, math.NaN(), math.Inf(-1), math.Inf(1), 1e300} {
		resp, err := s.send(&ua.CreateSubscriptionRequest{
			RequestedPublishingInterval: interval, RequestedLifetimeCount: 100, RequestedMaxKeepAliveCount: 10,
		})
		if err != nil {
			t.Fatalf("interval %v: %v", interval, err)
		}
		got := resp.(*ua.CreateSubscriptionResponse).RevisedPublishingInterval
		if !(got >= minPublishingInterval) {
			t.Errorf("interval %v revised to %v", interval, got)
		}
	}
	time.Sleep(200 * time.Millisecond) // let the subscription goroutines start
	h.canRead(h.mustConnect(""))
}

// Unknown ids and the items and subscriptions of another session are refused.
func TestSubscription_CannotTouchUnknownOrForeignOnes(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	owner := h.activeSession(h.dial())
	other := h.activeSession(h.dial())

	resp, err := owner.send(&ua.CreateSubscriptionRequest{
		RequestedPublishingInterval: 100, RequestedLifetimeCount: 1000, RequestedMaxKeepAliveCount: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	subID := resp.(*ua.CreateSubscriptionResponse).SubscriptionID
	resp, err = owner.send(&ua.CreateMonitoredItemsRequest{
		SubscriptionID: subID,
		ItemsToCreate: []*ua.MonitoredItemCreateRequest{
			gopcua.NewMonitoredItemCreateRequestWithDefaults(h.node("Feed.Rate"), ua.AttributeIDValue, 1),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	itemID := resp.(*ua.CreateMonitoredItemsResponse).Results[0].MonitoredItemID
	items := func() int {
		service := h.srv.gate.srv.MonitoredItemService
		service.Mu.Lock()
		defer service.Mu.Unlock()
		return len(service.Items)
	}

	for name, tc := range map[string]struct {
		id   uint32
		want ua.StatusCode
	}{
		"foreign": {itemID, ua.StatusBadSessionIDInvalid},
		"unknown": {itemID + 100, ua.StatusBadMonitoredItemIDInvalid},
	} {
		ids := []uint32{tc.id}
		resp, err = other.send(&ua.DeleteMonitoredItemsRequest{SubscriptionID: subID, MonitoredItemIDs: ids})
		if err != nil {
			t.Fatalf("%s delete: %v", name, err)
		}
		if got := resp.(*ua.DeleteMonitoredItemsResponse).Results[0]; got != tc.want {
			t.Errorf("%s delete = %v", name, got)
		}
		resp, err = other.send(&ua.SetMonitoringModeRequest{SubscriptionID: subID, MonitoredItemIDs: ids})
		if err != nil {
			t.Fatalf("%s mode: %v", name, err)
		}
		if got := resp.(*ua.SetMonitoringModeResponse).Results[0]; got != tc.want {
			t.Errorf("%s mode = %v", name, got)
		}
	}
	resp, err = other.send(&ua.DeleteSubscriptionsRequest{SubscriptionIDs: []uint32{subID, subID + 100}})
	if err != nil {
		t.Fatal(err)
	}
	want := []ua.StatusCode{ua.StatusBadSessionIDInvalid, ua.StatusBadSubscriptionIDInvalid}
	if got := resp.(*ua.DeleteSubscriptionsResponse).Results; !slices.Equal(got, want) {
		t.Errorf("foreign DeleteSubscriptions = %v, want %v", got, want)
	}
	if items() != 1 || h.subscriptions() != 1 {
		t.Fatalf("items = %d, subscriptions = %d, want the owner's left alone", items(), h.subscriptions())
	}

	// The owner still can.
	resp, err = owner.send(&ua.SetMonitoringModeRequest{SubscriptionID: subID, MonitoredItemIDs: []uint32{itemID}})
	if err != nil || resp.(*ua.SetMonitoringModeResponse).Results[0] != ua.StatusOK {
		t.Errorf("owner mode: %v", err)
	}
	resp, err = owner.send(&ua.DeleteMonitoredItemsRequest{SubscriptionID: subID, MonitoredItemIDs: []uint32{itemID}})
	if err != nil || resp.(*ua.DeleteMonitoredItemsResponse).Results[0] != ua.StatusOK {
		t.Errorf("owner delete: %v", err)
	}
	eventually(t, "the item to go", func() bool { return items() == 0 })
	resp, err = owner.send(&ua.DeleteSubscriptionsRequest{SubscriptionIDs: []uint32{subID}})
	if err != nil || resp.(*ua.DeleteSubscriptionsResponse).Results[0] != ua.StatusOK {
		t.Errorf("owner DeleteSubscriptions: %v", err)
	}
	eventually(t, "the subscription to go", func() bool { return h.subscriptions() == 0 })
}

// Closing a session takes its subscriptions with it: gopcua leaves them running.
func TestSession_CloseEndsItsSubscriptions(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	cl := h.mustConnect("")
	h.subscribe(cl, 1)
	if _, err := send(t, cl, h.clientToken(), &ua.CloseSessionRequest{}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if h.subscriptions() != 0 || h.sessions() != 0 {
		t.Errorf("subscriptions = %d, sessions = %d", h.subscriptions(), h.sessions())
	}
}

// clientToken is the token of the only session.
func (h *harness) clientToken() *ua.NodeID {
	h.t.Helper()
	g := h.srv.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.sessions) != 1 {
		h.t.Fatalf("sessions = %d, want 1", len(g.sessions))
	}
	for key := range g.sessions {
		token, err := ua.ParseNodeID(key)
		if err != nil {
			h.t.Fatal(err)
		}
		return token
	}
	return nil
}
