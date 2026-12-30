package sparkplug_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/cov"
	"github.com/fgjcarlos/lgb/internal/mqtt"
	"github.com/fgjcarlos/lgb/internal/retry"
	"github.com/fgjcarlos/lgb/internal/sparkplug"
)

// queueClient is a mock whose confirmation round trips and publishes can be
// scripted.
type queueClient struct {
	flakyMQTTClient
	// probe answers the confirmation round trip; nil means the broker answers.
	probe  atomic.Pointer[func(context.Context) error]
	probes atomic.Int32
	// before runs before each publish; an error fails it.
	before atomic.Pointer[func(topic string) error]
	// subscribing runs before each subscription.
	subscribing atomic.Pointer[func(topic string)]
}

func (c *queueClient) Subscribe(ctx context.Context, topic string, qos byte, handler mqtt.MessageHandler) error {
	if f := c.subscribing.Load(); f != nil {
		(*f)(topic)
	}
	return c.flakyMQTTClient.Subscribe(ctx, topic, qos, handler)
}

func (c *queueClient) Unsubscribe(ctx context.Context, topic string) error {
	if !strings.HasSuffix(topic, "/lgb-confirm") {
		return c.flakyMQTTClient.Unsubscribe(ctx, topic)
	}
	c.probes.Add(1)
	if f := c.probe.Load(); f != nil {
		return (*f)(ctx)
	}
	return nil
}

func (c *queueClient) Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error {
	if f := c.before.Load(); f != nil {
		if err := (*f)(topic); err != nil {
			return err
		}
	}
	return c.flakyMQTTClient.Publish(ctx, topic, qos, retained, payload)
}

func (c *queueClient) setProbe(f func(context.Context) error) { c.probe.Store(&f) }
func (c *queueClient) setBefore(f func(string) error)         { c.before.Store(&f) }

func deadProbe(context.Context) error { return errors.New("no answer") }

func floatTags(names ...string) []sparkplug.TagDef {
	var tags []sparkplug.TagDef
	for _, n := range names {
		tags = append(tags, sparkplug.TagDef{Name: n, SparkplugType: "Float"})
	}
	return tags
}

var twoPLCs = []sparkplug.DeviceConfig{
	{DeviceID: "plc-a", Tags: floatTags("A", "B")},
	{DeviceID: "plc-b", Tags: floatTags("A")},
}

func openQueue(t *testing.T, path string, limit int, log *slog.Logger) *sparkplug.Queue {
	t.Helper()
	q, err := sparkplug.OpenQueue(path, limit, log)
	if err != nil {
		t.Fatalf("OpenQueue: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func newQueue(t *testing.T) *sparkplug.Queue {
	t.Helper()
	return openQueue(t, filepath.Join(t.TempDir(), "outbox.db"), 1000000, nil)
}

// startQueueNode starts a node with the given PLCs connected.
func startQueueNode(t *testing.T, c *queueClient, cfg sparkplug.EdgeNodeConfig) *sparkplug.EdgeNode {
	t.Helper()
	cfg.GroupID, cfg.NodeID, cfg.Client = "plant-a", "lgb-1", c
	if cfg.Devices == nil {
		cfg.Devices = twoPLCs
	}
	cfg.RetryOptions = &retry.Options{Initial: time.Millisecond, Max: 5 * time.Millisecond}
	en := sparkplug.NewEdgeNode(cfg)
	for _, d := range cfg.Devices {
		en.HandlePLCConnection(d.DeviceID, true)
	}
	startNode(t, en)
	return en
}

func loseBroker(t *testing.T, c *queueClient, en *sparkplug.EdgeNode) {
	t.Helper()
	c.connectFails.Store(true)
	c.simulateConnectionLost(errors.New("EOF"))
	eventually(t, "offline", func() bool { return en.State() == sparkplug.Offline || en.State() == sparkplug.Connecting })
}

func restoreBroker(t *testing.T, c *queueClient, en *sparkplug.EdgeNode) {
	t.Helper()
	c.connectFails.Store(false)
	waitOnline(t, en)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func await(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no confirmation started")
	}
}

func queued(en *sparkplug.EdgeNode) int {
	size, _, _ := en.QueueStats()
	return size
}

func discarded(en *sparkplug.EdgeNode) uint64 {
	_, n, _ := en.QueueStats()
	return n
}

func waitQueued(t *testing.T, en *sparkplug.EdgeNode, n int) {
	t.Helper()
	eventually(t, fmt.Sprintf("%d queued changes (have %d)", n, queued(en)), func() bool { return queued(en) == n })
}

// stamp is the timestamp of the i-th value of a test.
func stamp(i int) time.Time { return time.UnixMilli(1_700_000_000_000 + int64(i)*1000) }

func change(en *sparkplug.EdgeNode, plc, tag string, v float32, i int) {
	en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: plc, Tag: tag, Value: v, Timestamp: stamp(i), Quality: "good"})
}

// dataSince lists the metrics of the DDATA published after message n as
// "plc/tag=value", with a "*" when they are historical.
func dataSince(t *testing.T, c *queueClient, n int) []string {
	t.Helper()
	var out []string
	for _, p := range c.getPublished()[n:] {
		parts := strings.Split(p.Topic, "/")
		if parts[2] != "DDATA" {
			continue
		}
		seen := map[string]bool{}
		for _, m := range decode(t, p.Payload).Metrics {
			if seen[m.GetName()] {
				t.Errorf("tag %s twice in one message", m.GetName())
			}
			seen[m.GetName()] = true
			s := fmt.Sprintf("%s/%s=%v", parts[4], m.GetName(), m.GetFloatValue())
			if m.GetIsNull() {
				s = fmt.Sprintf("%s/%s=null", parts[4], m.GetName())
			}
			if m.GetIsHistorical() {
				s += "*"
			}
			out = append(out, s)
		}
	}
	return out
}

func waitData(t *testing.T, c *queueClient, n int, want ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(dataSince(t, c, n)) < len(want) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // nothing else may follow
	if got := dataSince(t, c, n); !slices.Equal(got, want) {
		t.Fatalf("data = %v; want %v", got, want)
	}
}

func TestStoreForward_OutageArrivesAfterBirthInOrder(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 1, 1)
	change(en, "plc-a", "B", 2, 2)
	change(en, "plc-a", "A", 3, 3)
	change(en, "plc-a", "A", 3, 4) // unchanged: not queued, even without change-on-value
	change(en, "plc-b", "A", 4, 5)
	waitQueued(t, en, 4)

	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*", "plc-a/B=2*", "plc-a/A=3*", "plc-b/A=4*")
	if got, want := topicsSince(&c.flakyMQTTClient, n)[:3], []string{"NBIRTH", "DBIRTH/plc-a", "DBIRTH/plc-b"}; !slices.Equal(got, want) {
		t.Errorf("first messages = %v; want %v", got, want)
	}
	var stamps []uint64
	for i, p := range c.getPublished()[n:] {
		pl := decode(t, p.Payload)
		if pl.GetSeq() != uint64(i) || p.QoS != 0 {
			t.Errorf("message %d: seq %d qos %d", i, pl.GetSeq(), p.QoS)
		}
		if strings.Contains(p.Topic, "/DDATA/") {
			for _, m := range pl.Metrics {
				stamps = append(stamps, m.GetTimestamp())
			}
		}
	}
	var want []uint64
	for _, i := range []int{1, 2, 3, 5} {
		want = append(want, uint64(stamp(i).UnixMilli()))
	}
	if !slices.Equal(stamps, want) {
		t.Errorf("timestamps = %v; want %v", stamps, want)
	}

	// Confirmed changes are deleted and not sent again.
	waitQueued(t, en, 0)
	n = len(c.getPublished())
	loseBroker(t, c, en)
	restoreBroker(t, c, en)
	waitData(t, c, n)
}

func TestStoreForward_DeadbandApplies(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t), ChangeOnValue: true})
	loseBroker(t, c, en)
	for i, v := range []float32{10, 10.5, 12} {
		en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "A", Value: v, Timestamp: stamp(i), Deadband: cov.Deadband{Absolute: 1}})
	}
	waitQueued(t, en, 2)
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=10*", "plc-a/A=12*")
}

// Without change-on-value the deadband of a tag is ignored: every change counts.
func TestStoreForward_NoDeadbandWithoutChangeOnValue(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	for i, v := range []float32{10, 10.5} {
		en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "A", Value: v, Timestamp: stamp(i), Deadband: cov.Deadband{Absolute: 1}})
	}
	waitQueued(t, en, 2)
}

func TestStoreForward_LimitDiscardsOldest(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: openQueue(t, filepath.Join(t.TempDir(), "outbox.db"), 3, log), Log: log})
	loseBroker(t, c, en)
	for i := 1; i <= 5; i++ {
		change(en, "plc-a", "A", float32(i), i)
	}
	eventually(t, "2 discarded", func() bool { return discarded(en) == 2 })
	waitQueued(t, en, 3)
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "queue full") {
		t.Errorf("logs lack the queue full warning: %s", out)
	}
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=3*", "plc-a/A=4*", "plc-a/A=5*")
}

// A clean stop during an outage saves what is in memory, and the queue survives
// the restart. The path has the characters a database URI must escape.
func TestStoreForward_SurvivesRestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "data dir ?#%'", "outbox.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &queueClient{}
	q := openQueue(t, path, 1000000, nil)
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: q})
	loseBroker(t, c, en)
	var want []string
	for i := 1; i <= 500; i++ {
		change(en, "plc-a", "A", float32(i), i)
		want = append(want, fmt.Sprintf("plc-a/A=%d*", i))
	}
	if err := en.Stop(); err != nil { // most changes are still in memory
		t.Fatalf("Stop: %v", err)
	}
	if err := q.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("queue file: %v", err)
	}

	c2 := &queueClient{}
	en2 := startQueueNode(t, c2, sparkplug.EdgeNodeConfig{Queue: openQueue(t, path, 1000000, nil)})
	waitData(t, c2, 0, want...)
	waitQueued(t, en2, 0)
}

func TestStoreForward_LiveValuesGoFirst(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	for i := 1; i <= 3; i++ {
		change(en, "plc-a", "A", float32(i), i)
	}
	waitQueued(t, en, 3)
	var sent atomic.Bool
	c.setBefore(func(topic string) error {
		if strings.Contains(topic, "/DDATA/") && sent.CompareAndSwap(false, true) {
			change(en, "plc-a", "B", 9, 9) // arrives while the queue drains
		}
		return nil
	})
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*", "plc-a/B=9", "plc-a/A=2*", "plc-a/A=3*")
}

func TestStoreForward_UnbornDeviceWaits(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 1, 1)
	change(en, "plc-b", "A", 2, 2)
	waitQueued(t, en, 2)
	en.HandlePLCConnection("plc-b", false)
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*")
	waitQueued(t, en, 1)

	n = len(c.getPublished())
	en.HandlePLCConnection("plc-b", true)
	waitData(t, c, n, "plc-b/A=2*")
	if got := topicsSince(&c.flakyMQTTClient, n)[0]; got != "DBIRTH/plc-b" {
		t.Errorf("first message = %s; want the DBIRTH", got)
	}
	waitQueued(t, en, 0)
}

func plcConfig(names map[string][]string) *config.Config {
	cfg := &config.Config{}
	for plc, tags := range names {
		p := config.PLC{Name: plc}
		for _, tag := range tags {
			p.Tags = append(p.Tags, config.TagDef{Name: tag, Type: "Float"})
		}
		cfg.PLCs = append(cfg.PLCs, p)
	}
	return cfg
}

func TestStoreForward_RemovedTagAndPLCDiscarded(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 1, 1)
	change(en, "plc-a", "B", 2, 2)
	change(en, "plc-b", "A", 3, 3)
	waitQueued(t, en, 3)
	en.Reload(plcConfig(map[string][]string{"plc-a": {"A"}})) // plc-b and tag B go away
	eventually(t, "the removed PLC to be discarded", func() bool { return discarded(en) == 1 })

	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*")
	waitQueued(t, en, 0)
	if got := discarded(en); got != 2 {
		t.Errorf("discarded = %d; want 2", got)
	}
}

// Rows of a PLC that was removed while the node was stopped are discarded when
// it goes online.
func TestStoreForward_RemovedPLCDiscardedOnConnect(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "outbox.db")
	c := &queueClient{}
	q := openQueue(t, path, 100, nil)
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: q})
	loseBroker(t, c, en)
	change(en, "plc-b", "A", 1, 1)
	_ = en.Stop()
	_ = q.Close()

	c2 := &queueClient{}
	en2 := startQueueNode(t, c2, sparkplug.EdgeNodeConfig{Queue: openQueue(t, path, 100, nil), Devices: twoPLCs[:1]})
	waitData(t, c2, 0)
	waitQueued(t, en2, 0)
	if got := discarded(en2); got != 1 {
		t.Errorf("discarded = %d; want 1", got)
	}
}

func TestStoreForward_BadQualityIsNull(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "A", Timestamp: stamp(7), Quality: "bad"})
	waitQueued(t, en, 1)
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=null*")
	pubs := c.getPublished()
	m := metricsOf(t, pubs[len(pubs)-1])["A"]
	if m.GetDatatype() != spFloat || m.GetValue() != nil || m.GetTimestamp() != uint64(stamp(7).UnixMilli()) {
		t.Errorf("metric = %v; want a null Float with its timestamp", m)
	}
}

// A publish into a dead connection succeeds: without an answer from the broker
// it is sent again after the reconnection.
func TestStoreForward_UnconfirmedSentAgain(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	c.setProbe(deadProbe)
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	change(en, "plc-a", "A", 1, 1)
	waitData(t, c, 0, "plc-a/A=1")
	loseBroker(t, c, en)
	n := len(c.getPublished())
	c.probe.Store(nil)
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*")
	waitQueued(t, en, 0)
}

// Without a new change after the loss, a crash must not lose what is in memory.
func TestStoreForward_UnconfirmedStoredWithoutNewChange(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	c.setProbe(deadProbe)
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	change(en, "plc-a", "A", 1, 1)
	waitData(t, c, 0, "plc-a/A=1")
	loseBroker(t, c, en)
	waitQueued(t, en, 1)
}

// The host may reconnect to a restarted broker later than the node does.
func TestStoreForward_HistoryWaitsForHosts(t *testing.T) {
	t.Parallel()
	const delay = 1500 * time.Millisecond
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t), HistoryDelay: delay})
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 1, 1)
	waitQueued(t, en, 1)
	n, from := len(c.getPublished()), time.Now()
	restoreBroker(t, c, en)
	change(en, "plc-a", "A", 2, 2)
	waitData(t, c, n, "plc-a/A=2")
	if waited := time.Since(from); waited > delay/2 {
		t.Errorf("live value after %v", waited)
	}
	waitData(t, c, n, "plc-a/A=2", "plc-a/A=1*")
	if waited := time.Since(from); waited < delay {
		t.Errorf("history after %v; want at least %v", waited, delay)
	}
}

// A limit lowered between restarts is applied on open and reported.
func TestOpenQueue_LoweredLimitDiscardsAndReports(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "outbox.db")
	q := openQueue(t, path, 100, nil)
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: q})
	loseBroker(t, c, en)
	for i := range 10 {
		change(en, "plc-a", "A", float32(i), i)
	}
	waitQueued(t, en, 10)
	if err := en.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if size, discarded := openQueue(t, path, 3, nil).Stats(); size != 3 || discarded != 7 {
		t.Errorf("size = %d, discarded = %d; want 3 and 7", size, discarded)
	}
}

func TestStoreForward_ConfirmedNotSentAgain(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	change(en, "plc-a", "A", 1, 1)
	waitData(t, c, 0, "plc-a/A=1")
	eventually(t, "a confirmation", func() bool { return c.probes.Load() > 0 })
	time.Sleep(20 * time.Millisecond)
	loseBroker(t, c, en)
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n)
	if queued(en) != 0 {
		t.Errorf("queued = %d; want 0", queued(en))
	}
}

// An answer received after a reconnection says nothing about what was published
// on the old connection.
func TestStoreForward_StaleConfirmationIgnored(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.setProbe(func(ctx context.Context) error {
		if calls.Add(1) > 1 {
			return errors.New("no answer")
		}
		close(entered)
		<-release
		return nil
	})
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 1, 1)
	waitQueued(t, en, 1)
	restoreBroker(t, c, en)
	await(t, entered) // the page is sent, its confirmation is in flight
	loseBroker(t, c, en)
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*") // sent again on the new connection
	close(release)
	eventually(t, "another confirmation", func() bool { return calls.Load() > 1 })
	if queued(en) != 1 {
		t.Errorf("queued = %d; want 1: the old answer confirmed it", queued(en))
	}
}

// A rebirth request can put the node online on a new connection before the
// changes of the old one are requeued: a late answer must not confirm them.
func TestStoreForward_RebirthDuringReconnectConfirmsNothingOld(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.setProbe(func(context.Context) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	})
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	change(en, "plc-a", "A", 1, 1)
	await(t, entered)

	var once atomic.Bool
	hook := func(string) {
		if !once.CompareAndSwap(false, true) {
			return
		}
		requestRebirth(t, &c.flakyMQTTClient) // births go out on the new connection
		close(release)                        // and the old answer arrives
		time.Sleep(50 * time.Millisecond)
	}
	n := len(c.getPublished())
	c.subscribing.Store(&hook)
	loseBroker(t, c, en)
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*")
}

func TestStoreForward_FailedPublishStored(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	n := len(c.getPublished())
	c.publishFails.Store(1)
	change(en, "plc-a", "A", 1, 1)
	waitData(t, c, n, "plc-a/A=1*")
	waitQueued(t, en, 0)
}

func TestStoreForward_SlowConfirmationDoesNotDelayLive(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	entered := make(chan struct{}, 1)
	c.setProbe(func(ctx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	change(en, "plc-a", "A", 1, 1)
	await(t, entered)
	start := time.Now()
	change(en, "plc-a", "A", 2, 2)
	waitData(t, c, 0, "plc-a/A=1", "plc-a/A=2")
	if err := en.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("live value and stop took %v with a confirmation in flight", d)
	}
}

func TestStoreForward_Stop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		ndeathFail bool
		offline    bool
		want       int
	}{
		{"NDEATH acknowledged confirms", false, false, 0},
		{"NDEATH failed stores", true, false, 1},
		{"no connection stores", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "outbox.db")
			c := &queueClient{}
			c.setProbe(deadProbe)
			q := openQueue(t, path, 100, nil)
			en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: q})
			change(en, "plc-a", "A", 1, 1)
			waitData(t, c, 0, "plc-a/A=1")
			if tc.offline {
				loseBroker(t, c, en)
			}
			if tc.ndeathFail {
				c.setBefore(func(topic string) error {
					if strings.Contains(topic, "/NDEATH/") {
						return errors.New("publish failed")
					}
					return nil
				})
			}
			if err := en.Stop(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if got := queued(en); got != tc.want {
				t.Errorf("queued after Stop = %d; want %d", got, tc.want)
			}
		})
	}
}

// Without a queue nothing changes: no confirmation traffic, nothing kept.
func TestStoreForward_Disabled(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{})
	change(en, "plc-a", "A", 1, 1)
	waitData(t, c, 0, "plc-a/A=1")
	time.Sleep(1200 * time.Millisecond)
	if c.probes.Load() != 0 {
		t.Error("confirmation traffic without a queue")
	}
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 2, 2)
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n)
	if _, _, ok := en.QueueStats(); ok {
		t.Error("QueueStats reports a queue")
	}
}

// The unconfirmed changes held in memory are bounded: the oldest are forgotten.
func TestStoreForward_UnconfirmedBounded(t *testing.T) {
	t.Parallel()
	c := &queueClient{}
	c.setProbe(deadProbe)
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t)})
	sparkplug.SetMaxUnconfirmed(en, 3)
	for i := 1; i <= 5; i++ {
		change(en, "plc-a", "A", float32(i), i)
	}
	waitData(t, c, 0, "plc-a/A=1", "plc-a/A=2", "plc-a/A=3", "plc-a/A=4", "plc-a/A=5")
	loseBroker(t, c, en)
	n := len(c.getPublished())
	c.probe.Store(nil)
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=3*", "plc-a/A=4*", "plc-a/A=5*")
	if got := discarded(en); got != 2 {
		t.Errorf("discarded = %d; want 2", got)
	}
}

// History keeps the datatype the DBIRTH announced.
func TestStoreForward_HistoryKeepsDatatype(t *testing.T) {
	t.Parallel()
	values := map[string]any{
		"Boolean": true, "Int8": int8(-8), "Int16": int16(-16), "Int32": int32(-32), "Int64": int64(-64),
		"UInt8": uint8(8), "UInt16": uint16(16), "UInt32": uint32(32), "UInt64": uint64(64),
		"Float": float32(1.5), "Double": 2.5, "String": "text",
	}
	var tags []sparkplug.TagDef
	for typ := range values {
		tags = append(tags, sparkplug.TagDef{Name: typ, SparkplugType: typ})
	}
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: newQueue(t),
		Devices: []sparkplug.DeviceConfig{{DeviceID: "plc-a", Tags: tags}}})
	announced := map[string]uint32{}
	for _, p := range c.getPublished() {
		if strings.Contains(p.Topic, "/DBIRTH/") {
			for _, m := range decode(t, p.Payload).Metrics {
				announced[m.GetName()] = m.GetDatatype()
			}
		}
	}
	loseBroker(t, c, en)
	for typ, v := range values {
		en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: typ, Value: v, Timestamp: stamp(1)})
	}
	waitQueued(t, en, len(values))
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitQueued(t, en, 0)
	got := map[string]bool{}
	for _, p := range c.getPublished()[n:] {
		if !strings.Contains(p.Topic, "/DDATA/") {
			continue
		}
		for _, m := range decode(t, p.Payload).Metrics {
			got[m.GetName()] = true
			if m.GetDatatype() != announced[m.GetName()] {
				t.Errorf("%s: datatype %d; DBIRTH announced %d", m.GetName(), m.GetDatatype(), announced[m.GetName()])
			}
			if v := sparkplug.DecodeMetricValue(m); fmt.Sprint(v) != fmt.Sprint(values[m.GetName()]) {
				t.Errorf("%s = %v; want %v", m.GetName(), v, values[m.GetName()])
			}
		}
	}
	if len(got) != len(values) {
		t.Errorf("history of %d tags; want %d", len(got), len(values))
	}
}

// Confirmed rows that cannot be deleted (a full disk) are not published again.
func TestStoreForward_FailedDeleteIsNotSentAgain(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "outbox.db")
	c := &queueClient{}
	en := startQueueNode(t, c, sparkplug.EdgeNodeConfig{Queue: openQueue(t, path, 100, nil)})
	loseBroker(t, c, en)
	change(en, "plc-a", "A", 1, 1)
	waitQueued(t, en, 1)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER fail BEFORE DELETE ON outbox BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	n := len(c.getPublished())
	restoreBroker(t, c, en)
	waitData(t, c, n, "plc-a/A=1*")
	time.Sleep(2500 * time.Millisecond) // two ticks
	waitData(t, c, n, "plc-a/A=1*")
	if _, err := db.Exec(`DROP TRIGGER fail`); err != nil {
		t.Fatal(err)
	}
	waitQueued(t, en, 0)
}
