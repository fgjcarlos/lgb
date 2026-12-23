package sparkplug_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/retry"
	"github.com/fgjcarlos/lgb/internal/sparkplug"
)

// flakyMQTTClient is a mock whose Connect or Publish can be made to fail.
type flakyMQTTClient struct {
	mockMQTTClient
	connectFails atomic.Bool
	publishFails atomic.Int32 // number of publishes still to fail
}

func (f *flakyMQTTClient) Connect(ctx context.Context) error {
	if f.connectFails.Load() {
		return errors.New("connection refused")
	}
	return f.mockMQTTClient.Connect(ctx)
}

func (f *flakyMQTTClient) Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error {
	if f.publishFails.Load() > 0 {
		f.publishFails.Add(-1)
		return errors.New("publish failed")
	}
	return f.mockMQTTClient.Publish(ctx, topic, qos, retained, payload)
}

func newRecoveryNode(client *flakyMQTTClient, deviceIDs ...string) *sparkplug.EdgeNode {
	var devices []sparkplug.DeviceConfig
	for _, id := range deviceIDs {
		devices = append(devices, sparkplug.DeviceConfig{DeviceID: id})
	}
	return sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
		GroupID:      "plant-a",
		NodeID:       "lgb-1",
		Client:       client,
		Devices:      devices,
		RetryOptions: &retry.Options{Initial: time.Millisecond, Max: 5 * time.Millisecond},
	})
}

func startNode(t *testing.T, en *sparkplug.EdgeNode) {
	t.Helper()
	if err := en.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = en.Stop() })
}

func waitOnline(t *testing.T, en *sparkplug.EdgeNode) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for en.State() != sparkplug.Online || !en.Connected() {
		if time.Now().After(deadline) {
			t.Fatalf("node not online: state=%v connected=%v", en.State(), en.Connected())
		}
		time.Sleep(time.Millisecond)
	}
}

// topicsSince returns "VERB/device" (or "VERB") for every publish after n.
func topicsSince(c *flakyMQTTClient, n int) []string {
	var out []string
	for _, p := range c.getPublished()[n:] {
		parts := strings.Split(p.Topic, "/")
		out = append(out, strings.Join(append([]string{parts[2]}, parts[4:]...), "/"))
	}
	return out
}

func waitTopic(t *testing.T, c *flakyMQTTClient, n int, topic string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Contains(topicsSince(c, n), topic) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s published; got %v", topic, topicsSince(c, n))
		}
		time.Sleep(time.Millisecond)
	}
}

// TestEdgeNode_Reconnect_ResumesDDATA: after a broker restart the node must be
// ONLINE again and publish data, with one set of births per connection.
func TestEdgeNode_Reconnect_ResumesDDATA(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	en := newRecoveryNode(c, "plc-a")
	startNode(t, en)

	for i := 0; i < 5; i++ {
		n := len(c.getPublished())
		c.simulateConnectionLost(errors.New("EOF"))
		waitOnline(t, en)
		en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "T", Value: float32(i), Timestamp: time.Now()})
		waitTopic(t, c, n, "DDATA/plc-a")
		if got, want := topicsSince(c, n), []string{"NBIRTH", "DBIRTH/plc-a", "DDATA/plc-a"}; !slices.Equal(got, want) {
			t.Fatalf("reconnect %d published %v; want %v", i, got, want)
		}
	}
}

// TestEdgeNode_Start_BrokerDown_ConnectsLater: a broker that is down at boot
// must not disable Sparkplug until the next restart.
func TestEdgeNode_Start_BrokerDown_ConnectsLater(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	c.connectFails.Store(true)
	en := newRecoveryNode(c, "plc-a")
	startNode(t, en)
	time.Sleep(20 * time.Millisecond)
	if en.State() == sparkplug.Online {
		t.Fatal("node online without a broker")
	}

	c.connectFails.Store(false)
	waitOnline(t, en)
	if got := len(c.getSubscriptions()); got != 2 {
		t.Errorf("subscriptions = %d; want 2 (NCMD + DCMD)", got)
	}
}

// TestEdgeNode_FailedNBIRTH_IsRetried: a connection whose NBIRTH fails must not
// leave the node connected but silent.
func TestEdgeNode_FailedNBIRTH_IsRetried(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	c.publishFails.Store(2)
	en := newRecoveryNode(c, "plc-a")
	startNode(t, en)
	waitOnline(t, en)
}

// TestEdgeNode_Stop_WhileBrokerDown returns and allows a later Start.
func TestEdgeNode_Stop_WhileBrokerDown(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	c.connectFails.Store(true)
	en := newRecoveryNode(c, "plc-a")
	if err := en.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := en.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := en.Start(cancelled); err == nil {
		t.Fatal("Start on a cancelled context succeeded")
	}
	_ = en.Stop() // must not panic after a failed Start

	c.connectFails.Store(false)
	startNode(t, en)
	waitOnline(t, en)
}

// TestEdgeNode_Reload_FollowsPLCs: devices added and removed at runtime are
// born and declared dead, and data of a removed device is dropped.
func TestEdgeNode_Reload_FollowsPLCs(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	en := newRecoveryNode(c)
	plcs := func(names ...string) *config.Config {
		cfg := &config.Config{}
		for _, n := range names {
			cfg.PLCs = append(cfg.PLCs, config.PLC{Name: n, Tags: []config.TagDef{{Name: "T", Type: "Float"}}})
		}
		return cfg
	}
	en.Reload(plcs("plc-a")) // before Start: only stored
	if n := len(c.getPublished()); n != 0 {
		t.Fatalf("Reload before Start published %d messages", n)
	}
	startNode(t, en)

	n := len(c.getPublished())
	en.Reload(plcs("plc-a", "plc-b"))
	if got, want := topicsSince(c, n), []string{"NBIRTH", "DBIRTH/plc-a", "DBIRTH/plc-b"}; !slices.Equal(got, want) {
		t.Fatalf("add published %v; want %v", got, want)
	}

	n = len(c.getPublished())
	en.Reload(plcs("plc-a", "plc-b"))
	if got := topicsSince(c, n); len(got) != 0 {
		t.Fatalf("unchanged reload published %v", got)
	}

	en.Reload(plcs("plc-b"))
	if got, want := topicsSince(c, n), []string{"DDEATH/plc-a", "NBIRTH", "DBIRTH/plc-b"}; !slices.Equal(got, want) {
		t.Fatalf("remove published %v; want %v", got, want)
	}

	n = len(c.getPublished())
	for _, name := range []string{"plc-a", "plc-b"} {
		en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: name, Tag: "T", Value: float32(1), Timestamp: time.Now()})
	}
	waitTopic(t, c, n, "DDATA/plc-b")
	if got := topicsSince(c, n); !slices.Equal(got, []string{"DDATA/plc-b"}) {
		t.Fatalf("data published %v; want only plc-b", got)
	}
}
