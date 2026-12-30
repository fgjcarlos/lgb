// channel_test.go — what gopcua does with channels, through the gate: token
// renewal, a session moving with its subscriptions, and recovery.
package opcua

import (
	"fmt"
	"testing"
	"time"

	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// dataChange waits for the next data change.
func dataChange(t *testing.T, notifications <-chan *gopcua.PublishNotificationData) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case n := <-notifications:
			if _, ok := n.Value.(*ua.DataChangeNotification); ok {
				return
			}
		case <-timeout:
			t.Fatal("no data change")
		}
	}
}

func TestChannel_TokenRenewalKeepsTheSession(t *testing.T) {
	if raceDetector {
		// gopcua v0.9.5 rewrites the policy and mode of the channel, with the same
		// values, while other goroutines read them. CI runs this test on its own.
		t.Skip("a token renewal is a data race inside gopcua")
	}
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt"})
	// The shortest lifetimes renew every 1.5 s.
	cl := h.newClient(append(h.options(modeSE, fixtureOperator, fixtureSecret),
		gopcua.Lifetime(2*time.Second))...)
	if err := cl.Connect(testContext(t)); err != nil {
		t.Fatalf("connect: %v", err)
	}
	notifications := h.subscribe(cl, 1)
	channel, token := cl.SecureChannel(), h.clientToken()

	for start := time.Now(); time.Since(start) < 5*time.Second; {
		dataChange(t, notifications)
		h.canRead(cl)
		time.Sleep(100 * time.Millisecond)
	}
	if got := h.write(cl); got != ua.StatusOK {
		t.Errorf("write after renewals = %v", got)
	}
	if cl.SecureChannel() != channel || h.clientToken().String() != token.String() || h.subscriptions() != 1 {
		t.Error("the session or its channel was replaced")
	}
}

// A moved session keeps its subscriptions, and each Publish is answered on the
// channel it arrived on.
func TestChannel_MovedSessionPublishesOnItsNewChannel(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true})
	old := h.activeSession(h.dial())
	resp, err := old.send(&ua.CreateSubscriptionRequest{
		RequestedPublishingInterval: 100, RequestedLifetimeCount: 1000, RequestedMaxKeepAliveCount: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	subID := resp.(*ua.CreateSubscriptionResponse).SubscriptionID
	if _, err := old.send(&ua.CreateMonitoredItemsRequest{
		SubscriptionID: subID,
		ItemsToCreate: []*ua.MonitoredItemCreateRequest{
			gopcua.NewMonitoredItemCreateRequestWithDefaults(h.node("Feed.Rate"), ua.AttributeIDValue, 1),
		},
	}); err != nil {
		t.Fatal(err)
	}
	publish := func(s *rawSession) {
		t.Helper()
		resp, err := s.send(&ua.PublishRequest{})
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if got := resp.(*ua.PublishResponse).SubscriptionID; got != subID {
			t.Fatalf("subscription = %d, want %d", got, subID)
		}
	}
	publish(old)

	moved := *old
	moved.cl = h.dial()
	if err := moved.activate(anonymousToken()); err != nil {
		t.Fatalf("move: %v", err)
	}
	for range 3 {
		publish(&moved)
	}
	_, err = old.send(&ua.PublishRequest{})
	wantStatus(t, "Publish on the old channel", err, ua.StatusBadSecureChannelIDInvalid)
}

// Data flows again after the connection is lost, whether the client gets its
// session back or has to make a new one.
func TestChannel_ReconnectResumesData(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt"})
	cl := h.newClient(append(h.options(modeSE, fixtureOperator, fixtureSecret),
		gopcua.AutoReconnect(true), gopcua.ReconnectInterval(50*time.Millisecond))...)
	if err := cl.Connect(testContext(t)); err != nil {
		t.Fatalf("connect: %v", err)
	}
	notifications := h.subscribe(cl, 1)

	old := cl.SecureChannel()
	h.srv.gate.mu.Lock()
	for _, s := range h.srv.gate.sessions {
		closeChannel(s.sc)
	}
	h.srv.gate.mu.Unlock()

	eventually(t, "a new channel", func() bool {
		sc := cl.SecureChannel()
		return sc != nil && sc != old && cl.State() == gopcua.Connected
	})
	for len(notifications) > 0 {
		<-notifications
	}
	dataChange(t, notifications)
	if h.sessions() != 1 {
		t.Errorf("sessions = %d, want 1", h.sessions())
	}
}

// The services gopcua implements for browsing work for an activated session.
func TestGate_BrowseServicesStillWork(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	s := h.activeSession(h.dial())

	browse := browseRequest()
	browse.RequestedMaxReferencesPerNode = 1
	resp, err := s.send(browse)
	if err != nil {
		t.Fatal(err)
	}
	first := resp.(*ua.BrowseResponse).Results[0]
	if len(first.References) != 1 || len(first.ContinuationPoint) == 0 {
		t.Fatalf("browse = %+v", first)
	}
	resp, err = s.send(&ua.BrowseNextRequest{ContinuationPoints: [][]byte{first.ContinuationPoint}})
	if err != nil || len(resp.(*ua.BrowseNextResponse).Results[0].References) != 1 {
		t.Errorf("BrowseNext: %v", err)
	}
	node := h.node("Feed.Rate")
	resp, err = s.send(&ua.RegisterNodesRequest{NodesToRegister: []*ua.NodeID{node}})
	if err != nil || resp.(*ua.RegisterNodesResponse).RegisteredNodeIDs[0].String() != node.String() {
		t.Errorf("RegisterNodes: %v", err)
	}
	if _, err := s.send(&ua.UnregisterNodesRequest{NodesToUnregister: []*ua.NodeID{node}}); err != nil {
		t.Errorf("UnregisterNodes: %v", err)
	}
}

func TestSession_ActivatedSessionsAreBounded(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true})
	cl := h.dial(h.options(modeSE, "", "")...)
	waiting := h.createSession(cl, time.Minute)
	first := h.activeSession(cl)
	for range maxAnonymousSessions - 1 {
		h.activeSession(cl)
	}

	wantStatus(t, "anonymous activation at the limit", waiting.activate(anonymousToken()), ua.StatusBadTooManySessions)
	if err := first.activate(anonymousToken()); err != nil {
		t.Errorf("reactivation at the limit: %v", err)
	}
	// Anonymous clients cannot lock the users out.
	h.canRead(h.mustConnect(fixtureViewer))

	if _, err := first.send(&ua.CloseSessionRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := waiting.activate(anonymousToken()); err != nil {
		t.Errorf("activation once there is room: %v", err)
	}

	// The rest of the places, taken as users would.
	h.srv.gate.mu.Lock()
	for i := range maxActiveSessions - len(h.srv.gate.sessions) {
		h.srv.gate.sessions[fmt.Sprint("user", i)] = &session{
			activated: true, caller: Caller{Username: "x"}, sc: waiting.sc(), timeout: time.Hour, lastUse: time.Now(),
		}
	}
	full := h.srv.gate.full(nil, false)
	h.srv.gate.sessions = map[string]*session{} // the invented ones cannot be closed
	h.srv.gate.mu.Unlock()
	if !full {
		t.Error("the table accepts more than maxActiveSessions")
	}
}
