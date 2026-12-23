package sparkplug_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/sparkplug"
	pb "github.com/fgjcarlos/lgb/internal/sparkplug/pb"
	"google.golang.org/protobuf/proto"
)

// Datatype numbers of the Sparkplug B specification.
const (
	spInt64   = 4
	spFloat   = 9
	spBoolean = 11
)

func decode(t *testing.T, payload []byte) *pb.Payload {
	t.Helper()
	var p pb.Payload
	if err := proto.Unmarshal(payload, &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return &p
}

func metricsOf(t *testing.T, p publishCall) map[string]*pb.Payload_Metric {
	t.Helper()
	out := map[string]*pb.Payload_Metric{}
	for _, m := range decode(t, p.Payload).Metrics {
		out[m.GetName()] = m
	}
	return out
}

func requestRebirth(t *testing.T, c *flakyMQTTClient) {
	t.Helper()
	subs := c.getSubscriptions()
	i := slices.IndexFunc(subs, func(s subscribeCall) bool { return strings.Contains(s.Topic, "/NCMD/") })
	if i < 0 {
		t.Fatal("no NCMD subscription")
	}
	subs[i].Handler(subs[i].Topic, buildRebirthNCMD(t))
}

// TestEdgeNode_BdSeq_MatchesWill: the will of each connection and every NBIRTH
// of that connection carry the same bdSeq, from 0 to 255 and back to 0.
func TestEdgeNode_BdSeq_MatchesWill(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	c.connectFails.Store(true) // a failed attempt must not use up a number
	en := newRecoveryNode(c, "plc-a")
	startNode(t, en)
	time.Sleep(10 * time.Millisecond)
	c.connectFails.Store(false)
	waitOnline(t, en)

	const sessions = 258
	for i := 0; i < sessions; i++ {
		if i > 0 {
			c.simulateConnectionLost(errors.New("EOF"))
			waitOnline(t, en)
		}
		n := len(c.getPublished())
		requestRebirth(t, c)
		pubs := c.getPublished()
		wills := c.sentWills()
		if len(wills) != i+1 {
			t.Fatalf("connections = %d; want %d", len(wills), i+1)
		}
		will := wills[i]
		if will.Topic != "spBv1.0/plant-a/NDEATH/lgb-1" || will.QoS != 1 || will.Retained {
			t.Fatalf("will = %+v", will)
		}
		want := uint64(i % 256)
		// The NBIRTH of the connection and the one of the rebirth.
		for what, p := range map[string]publishCall{
			"will": {Payload: will.Payload}, "NBIRTH": pubs[n-2], "rebirth NBIRTH": pubs[n],
		} {
			m := metricsOf(t, p)["bdSeq"]
			if m == nil || m.GetLongValue() != want || m.GetDatatype() != spInt64 {
				t.Fatalf("session %d: %s bdSeq = %v; want Int64 %d", i, what, m, want)
			}
		}
	}
}

// TestEdgeNode_Births_Content: the NBIRTH offers the rebirth command and no PLC
// tags; the DBIRTH has every tag with its type and its value or null.
func TestEdgeNode_Births_Content(t *testing.T) {
	t.Parallel()
	mc := &mockMQTTClient{}
	en := sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
		GroupID: "plant-a", NodeID: "lgb-1", Client: mc,
		Devices: []sparkplug.DeviceConfig{{DeviceID: "plc-a", Tags: []sparkplug.TagDef{
			{Name: "Good", SparkplugType: "Float"},
			{Name: "Bad", SparkplugType: "Boolean"},
			{Name: "Unread", SparkplugType: "Int64"},
		}}},
	})
	at := time.UnixMilli(1_700_000_000_000)
	en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "Good", Value: float32(1), Timestamp: at})
	en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "Good", Value: float32(2), Timestamp: at})
	en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "Bad", Timestamp: at, Quality: "bad"})
	en.HandlePLCConnection("plc-a", true)
	startNode(t, en)

	pubs := mc.getPublished()
	if len(pubs) != 2 || pubs[0].QoS != 0 || pubs[1].QoS != 0 {
		t.Fatalf("published %+v; want NBIRTH and DBIRTH with QoS 0", pubs)
	}
	node := metricsOf(t, pubs[0])
	rebirth := node["Node Control/Rebirth"]
	if len(node) != 2 || node["bdSeq"] == nil || rebirth.GetDatatype() != spBoolean || rebirth.GetValue() == nil || rebirth.GetBooleanValue() {
		t.Errorf("NBIRTH metrics = %v; want bdSeq and Node Control/Rebirth=false", node)
	}
	dev := metricsOf(t, pubs[1])
	if m := dev["Good"]; m.GetFloatValue() != 2 || m.GetDatatype() != spFloat || m.GetIsNull() || m.GetTimestamp() != uint64(at.UnixMilli()) {
		t.Errorf("Good = %v; want Float 2", m)
	}
	for name, datatype := range map[string]uint32{"Bad": spBoolean, "Unread": spInt64} {
		if m := dev[name]; !m.GetIsNull() || m.GetValue() != nil || m.GetDatatype() != datatype {
			t.Errorf("%s = %v; want null of type %d", name, m, datatype)
		}
	}
}

// TestEdgeNode_PLCConnection: a PLC is born when it connects, dies when the
// connection is lost and carries no value of the previous connection.
func TestEdgeNode_PLCConnection(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	en := newRecoveryNode(c, "plc-a", "plc-b")
	en.HandlePLCConnection("plc-b", false)
	startNode(t, en)
	if got, want := topicsSince(c, 0), []string{"NBIRTH", "DBIRTH/plc-a"}; !slices.Equal(got, want) {
		t.Fatalf("start published %v; want %v", got, want)
	}

	// Data of a PLC without a birth is held for its DBIRTH.
	n := len(c.getPublished())
	en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-b", Tag: "T", Value: float32(7), Timestamp: time.Now()})
	en.HandlePLCConnection("plc-b", true)
	waitTopic(t, c, n, "DBIRTH/plc-b")
	pubs := c.getPublished()[n:]
	if len(pubs) > 1 && strings.Contains(pubs[0].Topic, "DDATA") {
		t.Fatalf("DDATA before the DBIRTH: %v", topicsSince(c, n))
	}
	if m := metricsOf(t, pubs[0])["T"]; m.GetFloatValue() != 7 {
		t.Errorf("DBIRTH T = %v; want 7", m)
	}
	time.Sleep(20 * time.Millisecond) // drain the held update

	n = len(c.getPublished())
	en.HandlePLCConnection("plc-b", false)
	waitTopic(t, c, n, "DDEATH/plc-b")
	requestRebirth(t, c)
	en.HandlePLCConnection("plc-b", true)
	waitTopic(t, c, n, "DBIRTH/plc-b")
	if got, want := topicsSince(c, n), []string{"DDEATH/plc-b", "NBIRTH", "DBIRTH/plc-a", "DBIRTH/plc-b"}; !slices.Equal(got, want) {
		t.Fatalf("published %v; want %v", got, want)
	}
	for i, p := range c.getPublished()[n+1:] {
		if seq := decode(t, p.Payload).GetSeq(); seq != uint64(i) {
			t.Errorf("message %d after the NBIRTH has seq %d", i, seq)
		}
	}
	if m := metricsOf(t, c.getPublished()[n+3])["T"]; !m.GetIsNull() {
		t.Errorf("T after reconnecting = %v; want null", m)
	}
}

// TestEdgeNode_COV_BirthOfOnePLC: with change-on-value, a PLC that is born
// again has its values re-sent and the other PLCs do not.
func TestEdgeNode_COV_BirthOfOnePLC(t *testing.T) {
	t.Parallel()
	c := &flakyMQTTClient{}
	var devices []sparkplug.DeviceConfig
	for _, id := range []string{"plc-a", "plc-b"} {
		devices = append(devices, sparkplug.DeviceConfig{DeviceID: id, Tags: []sparkplug.TagDef{{Name: "T", SparkplugType: "Float"}}})
	}
	en := sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
		GroupID: "plant-a", NodeID: "lgb-1", Client: c, Devices: devices, ChangeOnValue: true,
	})
	scan := func() {
		for _, id := range []string{"plc-a", "plc-b"} {
			en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: id, Tag: "T", Value: float32(1), Timestamp: time.Now()})
		}
	}
	for _, id := range []string{"plc-a", "plc-b"} {
		en.HandlePLCConnection(id, true)
	}
	startNode(t, en)
	scan()
	waitTopic(t, c, 0, "DDATA/plc-b")

	en.HandlePLCConnection("plc-b", false)
	waitTopic(t, c, 0, "DDEATH/plc-b")
	n := len(c.getPublished())
	en.HandlePLCConnection("plc-b", true)
	waitTopic(t, c, n, "DBIRTH/plc-b")
	time.Sleep(10 * time.Millisecond) // the filter is cleared right after the publish
	scan()
	waitTopic(t, c, n, "DDATA/plc-b")
	if got, want := topicsSince(c, n), []string{"DBIRTH/plc-b", "DDATA/plc-b"}; !slices.Equal(got, want) {
		t.Fatalf("published %v; want %v", got, want)
	}
}

// TestEdgeNode_SlowBroker_DoesNotBlockScans: reporting tags and connections
// returns at once while a publish is stuck.
func TestEdgeNode_SlowBroker_DoesNotBlockScans(t *testing.T) {
	t.Parallel()
	c := &stuckMQTTClient{release: make(chan struct{})}
	en := sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
		GroupID: "plant-a", NodeID: "lgb-1", Client: c,
		Devices: []sparkplug.DeviceConfig{{DeviceID: "plc-a", Tags: []sparkplug.TagDef{{Name: "T", SparkplugType: "Float"}}}},
	})
	startNode(t, en)
	defer close(c.release)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			en.HandlePLCConnection("plc-a", i%2 == 0)
			en.HandleTagUpdate(sparkplug.TagUpdate{PLCName: "plc-a", Tag: "T", Value: float32(i), Timestamp: time.Now()})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the scan goroutine is blocked by the broker")
	}
}

// stuckMQTTClient publishes nothing but the NBIRTH until released.
type stuckMQTTClient struct {
	mockMQTTClient
	release chan struct{}
}

func (c *stuckMQTTClient) Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error {
	if !strings.Contains(topic, "/NBIRTH/") {
		select {
		case <-c.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.mockMQTTClient.Publish(ctx, topic, qos, retained, payload)
}
