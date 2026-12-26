package opcua

import (
	"context"
	"sync"
	"testing"
	"time"

	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func monitorRequest(sub uint32, node *ua.NodeID, n int) *ua.CreateMonitoredItemsRequest {
	req := &ua.CreateMonitoredItemsRequest{SubscriptionID: sub}
	for i := range n {
		req.ItemsToCreate = append(req.ItemsToCreate,
			gopcua.NewMonitoredItemCreateRequestWithDefaults(node, ua.AttributeIDValue, uint32(i+1)))
	}
	return req
}

func (s *rawSession) newSubscription(t *testing.T) uint32 {
	t.Helper()
	resp, err := s.send(&ua.CreateSubscriptionRequest{
		RequestedPublishingInterval: 100, RequestedLifetimeCount: 1000,
		RequestedMaxKeepAliveCount: 100, PublishingEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	return resp.(*ua.CreateSubscriptionResponse).SubscriptionID
}

// gopcua takes its two locks in opposite orders to create items and to delete
// a subscription: any client could wedge the server for good.
func TestSubscriptions_DeleteWhileMonitoringDoesNotWedge(t *testing.T) {
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	s := h.activeSession(h.dial(h.options(modeNone, "", "")...))
	node := h.node("Feed.Rate")
	for range 200 {
		sub := s.newSubscription(t)
		_, _ = s.send(monitorRequest(sub, node, 50))
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = s.send(&ua.DeleteSubscriptionsRequest{SubscriptionIDs: []uint32{sub}}) })
		wg.Go(func() { _, _ = s.send(monitorRequest(sub, node, 200)) })
		wg.Wait()
	}
}

func TestSubscriptions_ManyItemsDoNotStallOthers(t *testing.T) {
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	busy := h.activeSession(h.dial(h.options(modeNone, "", "")...))
	other := h.activeSession(h.dial(h.options(modeNone, "", "")...))
	node := h.node("Feed.Rate")
	resp, err := busy.send(monitorRequest(busy.newSubscription(t), node, 5000))
	if err != nil {
		t.Fatalf("CreateMonitoredItems: %v", err)
	}
	if got := len(resp.(*ua.CreateMonitoredItemsResponse).Results); got != 5000 {
		t.Fatalf("results = %d, want 5000", got)
	}
	start := time.Now()
	if _, err := other.send(monitorRequest(other.newSubscription(t), node, 1)); err != nil {
		t.Fatalf("other client: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("another client waited %s", took)
	}
}

func TestSubscriptions_ItemsOnlyOnOwnSubscription(t *testing.T) {
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	owner := h.activeSession(h.dial(h.options(modeNone, "", "")...))
	other := h.activeSession(h.dial(h.options(modeNone, "", "")...))
	node := h.node("Feed.Rate")
	for name, sub := range map[string]uint32{"another session's": owner.newSubscription(t), "unknown": 1 << 30} {
		_, err := other.send(monitorRequest(sub, node, 1))
		wantStatus(t, name+" subscription", err, ua.StatusBadSubscriptionIDInvalid)
	}
	_, err := owner.send(monitorRequest(1, node, 0))
	wantStatus(t, "no items", err, ua.StatusBadNothingToDo)
}

// Whatever keeps the gate busy, the gateway must still exit.
func TestStop_IsBounded(t *testing.T) {
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	h.srv.gate.mu.Lock()
	defer h.srv.gate.mu.Unlock()
	h.srv.stopWait = 50 * time.Millisecond
	done := make(chan struct{})
	go func() { defer close(done); _ = h.srv.Stop() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Stop did not return")
	}
}
