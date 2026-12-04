package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	pb "github.com/fgjcarlos/lgb/internal/sparkplug/pb"
	"google.golang.org/protobuf/proto"
)

func TestBrokerURLRequiresTLSHostnameWithoutUserinfo(t *testing.T) {
	for _, tc := range []struct {
		url   string
		valid bool
	}{{"ssl://broker.example:8883", true}, {"tcp://broker.example:1883", false}, {"ssl://user:pass@broker.example:8883", false}, {"ssl://:8883", false}} {
		_, err := brokerAddress(tc.url)
		if (err == nil) != tc.valid {
			t.Errorf("brokerAddress(%q) err=%v, valid=%v", tc.url, err, tc.valid)
		}
	}
}

func TestNumericNamedSparkplugMetrics(t *testing.T) {
	name, typ := "Temperature", uint32(10)
	payload, err := proto.Marshal(&pb.Payload{Metrics: []*pb.Payload_Metric{{Name: &name, Datatype: &typ, Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 21.5}}}})
	if err != nil {
		t.Fatal(err)
	}
	v := &samples{values: map[string]sample{}}
	if err := numeric("spBv1.0/Factory/DDATA/LGB/Line1", payload, v); err != nil {
		t.Fatal(err)
	}
	if got := v.values["Factory\x00LGB\x00Line1\x00Temperature"].value; got != 21.5 {
		t.Fatalf("Temperature = %v, want 21.5", got)
	}
	if err := numeric("spBv1.0/Factory/DDATA/LGB/Line1", []byte("invalid protobuf"), v); err == nil {
		t.Fatal("malformed payload accepted")
	}
}

func ptr[T any](v T) *T { return &v }

func intValue(v int64) *pb.Payload_Metric_IntValue {
	return &pb.Payload_Metric_IntValue{IntValue: uint32(v)}
}
func longValue(v int64) *pb.Payload_Metric_LongValue {
	return &pb.Payload_Metric_LongValue{LongValue: uint64(v)}
}

func marshalPayload(t *testing.T, metrics ...*pb.Payload_Metric) []byte {
	t.Helper()
	payload, err := proto.Marshal(&pb.Payload{Metrics: metrics})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return payload
}

func TestDecodeValueNumericDatatypes(t *testing.T) {
	cases := []struct {
		name   string
		metric *pb.Payload_Metric
		want   float64
		wantOK bool
	}{
		{"int8 negative", &pb.Payload_Metric{Datatype: ptr(spTypeInt8), Value: intValue(-12)}, -12, true},
		{"int8 max", &pb.Payload_Metric{Datatype: ptr(spTypeInt8), Value: intValue(127)}, 127, true},
		{"int8 min", &pb.Payload_Metric{Datatype: ptr(spTypeInt8), Value: intValue(-128)}, -128, true},
		{"int8 out of range", &pb.Payload_Metric{Datatype: ptr(spTypeInt8), Value: intValue(300)}, 0, false},
		{"int8 below range", &pb.Payload_Metric{Datatype: ptr(spTypeInt8), Value: intValue(-129)}, 0, false},
		{"int16 negative", &pb.Payload_Metric{Datatype: ptr(spTypeInt16), Value: intValue(-3000)}, -3000, true},
		{"int16 max", &pb.Payload_Metric{Datatype: ptr(spTypeInt16), Value: intValue(32767)}, 32767, true},
		{"int16 min", &pb.Payload_Metric{Datatype: ptr(spTypeInt16), Value: intValue(-32768)}, -32768, true},
		{"int16 out of range", &pb.Payload_Metric{Datatype: ptr(spTypeInt16), Value: intValue(40000)}, 0, false},
		{"int16 below range", &pb.Payload_Metric{Datatype: ptr(spTypeInt16), Value: intValue(-32769)}, 0, false},
		{"int32 negative", &pb.Payload_Metric{Datatype: ptr(spTypeInt32), Value: intValue(-70000)}, -70000, true},
		// Any uint32 is a valid int32 encoding, so the cast is exact.
		{"int32 high bit reinterpreted", &pb.Payload_Metric{Datatype: ptr(spTypeInt32), Value: intValue(-2147483648)}, -2147483648, true},
		{"int64 negative", &pb.Payload_Metric{Datatype: ptr(spTypeInt64), Value: longValue(-5000000000)}, -5000000000, true},
		{"uint8", &pb.Payload_Metric{Datatype: ptr(spTypeUInt8), Value: intValue(200)}, 200, true},
		{"uint16", &pb.Payload_Metric{Datatype: ptr(spTypeUInt16), Value: intValue(60000)}, 60000, true},
		{"uint32", &pb.Payload_Metric{Datatype: ptr(spTypeUInt32), Value: intValue(4000000000)}, 4000000000, true},
		{"uint64 above max int64", &pb.Payload_Metric{Datatype: ptr(spTypeUInt64), Value: &pb.Payload_Metric_LongValue{LongValue: math.MaxUint64}}, float64(math.MaxUint64), true},
		{"float", &pb.Payload_Metric{Datatype: ptr(spTypeFloat), Value: &pb.Payload_Metric_FloatValue{FloatValue: 1.5}}, 1.5, true},
		{"double", &pb.Payload_Metric{Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 21.5}}, 21.5, true},
		{"missing datatype", &pb.Payload_Metric{Value: intValue(1)}, 0, false},
		{"value type mismatched with datatype", &pb.Payload_Metric{Datatype: ptr(spTypeDouble), Value: intValue(1)}, 0, false},
		{"non-numeric datatype", &pb.Payload_Metric{Datatype: ptr(uint32(11)), Value: &pb.Payload_Metric_BooleanValue{BooleanValue: true}}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := decodeValue(tc.metric)
			if ok != tc.wantOK {
				t.Fatalf("decodeValue ok = %v, want %v", ok, tc.wantOK)
			}
			if !tc.wantOK {
				return
			}
			if got != tc.want {
				t.Fatalf("decodeValue = %v, want %v", got, tc.want)
			}
			if tc.metric.GetDatatype() == spTypeUInt64 && got < 0 {
				t.Fatalf("UInt64 decoded negative: %v", got)
			}
		})
	}
}

func TestIngestSkipsEmptyNullMissingAndMismatched(t *testing.T) {
	name := "Temperature"
	cases := []struct {
		name   string
		metric *pb.Payload_Metric
	}{
		{"empty name", &pb.Payload_Metric{Name: ptr(""), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 1}}},
		{"null value", &pb.Payload_Metric{Name: &name, Datatype: ptr(spTypeDouble), IsNull: ptr(true), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 1}}},
		{"missing datatype", &pb.Payload_Metric{Name: &name, Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 1}}},
		{"value type mismatched with datatype", &pb.Payload_Metric{Name: &name, Datatype: ptr(spTypeDouble), Value: intValue(1)}},
		{"int8 value outside its range", &pb.Payload_Metric{Name: &name, Datatype: ptr(spTypeInt8), Value: intValue(300)}},
		{"int16 value outside its range", &pb.Payload_Metric{Name: &name, Datatype: ptr(spTypeInt16), Value: intValue(40000)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := newSamples(0)
			if err := numeric("spBv1.0/g/DDATA/n/d", marshalPayload(t, tc.metric), v); err != nil {
				t.Fatal(err)
			}
			if len(v.values) != 0 {
				t.Fatalf("stored %d series, want 0", len(v.values))
			}
		})
	}
}

func TestUInt64AboveMaxInt64ExportsNonNegative(t *testing.T) {
	v := newSamples(0)
	payload := marshalPayload(t, &pb.Payload_Metric{
		Name:     ptr("Counter"),
		Datatype: ptr(spTypeUInt64),
		Value:    &pb.Payload_Metric_LongValue{LongValue: math.MaxUint64},
	})
	if err := numeric("spBv1.0/g/DDATA/n/d", payload, v); err != nil {
		t.Fatal(err)
	}
	got := v.values[seriesKey("g", "n", "d", "Counter")].value
	if got < 0 {
		t.Fatalf("UInt64 above MaxInt64 exported negative: %v", got)
	}
	if got != float64(math.MaxUint64) {
		t.Fatalf("UInt64 = %v, want %v", got, float64(math.MaxUint64))
	}
	var buf bytes.Buffer
	v.writeMetrics(&buf)
	if strings.Contains(buf.String(), "} -") {
		t.Fatalf("exposition contains a negative value:\n%s", buf.String())
	}
}

func TestTopicValidation(t *testing.T) {
	payload := marshalPayload(t, &pb.Payload_Metric{Name: ptr("m"), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 1}})
	for _, tc := range []struct {
		name  string
		topic string
	}{
		{"bad prefix", "spBv2.0/g/DDATA/n/d"},
		{"too few parts", "spBv1.0/g/DDATA/n"},
		{"too many parts", "spBv1.0/g/DDATA/n/d/extra"},
		{"wrong message type", "spBv1.0/g/NDATA/n/d"},
		{"empty group", "spBv1.0//DDATA/n/d"},
		{"empty node", "spBv1.0/g/DDATA//d"},
		{"empty device", "spBv1.0/g/DDATA/n/"},
		{"empty node-level node", "spBv1.0/g/NDEATH/"},
		{"four-part DDATA", "spBv1.0/g/DDATA/n"},
		{"five-part NDEATH", "spBv1.0/g/NDEATH/n/d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := numeric(tc.topic, payload, newSamples(0)); err == nil {
				t.Fatalf("numeric(%q) accepted an invalid topic", tc.topic)
			}
			if err := newSamples(0).handle(tc.topic, payload); err == nil {
				t.Fatalf("handle(%q) accepted an invalid topic", tc.topic)
			}
		})
	}
}

func TestDeviceLifecycleDropsSeries(t *testing.T) {
	seed := func(t *testing.T) *samples {
		t.Helper()
		v := newSamples(0)
		for _, d := range []struct{ topic, device, metric string }{
			{"spBv1.0/g/DDATA/n1/devA", "devA", "a"},
			{"spBv1.0/g/DDATA/n1/devB", "devB", "b"},
			{"spBv1.0/g/DDATA/n2/devA", "devA", "c"},
		} {
			payload := marshalPayload(t, &pb.Payload_Metric{Name: ptr(d.metric), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 1}})
			if err := numeric(d.topic, payload, v); err != nil {
				t.Fatal(err)
			}
		}
		return v
	}

	t.Run("DDEATH drops one device", func(t *testing.T) {
		v := seed(t)
		if err := v.handle("spBv1.0/g/DDEATH/n1/devA", nil); err != nil {
			t.Fatalf("handle(DDEATH): %v", err)
		}
		if _, ok := v.values[seriesKey("g", "n1", "devA", "a")]; ok {
			t.Fatal("DDEATH did not drop n1/devA")
		}
		if _, ok := v.values[seriesKey("g", "n1", "devB", "b")]; !ok {
			t.Fatal("DDEATH dropped an unrelated device")
		}
		if _, ok := v.values[seriesKey("g", "n2", "devA", "c")]; !ok {
			t.Fatal("DDEATH dropped a series of another node")
		}
	})

	t.Run("NDEATH drops every device of the node", func(t *testing.T) {
		v := seed(t)
		// Spec-shaped NDEATH: spBv1.0/<group>/NDEATH/<node>, four parts, no device.
		if err := v.handle("spBv1.0/g/NDEATH/n1", nil); err != nil {
			t.Fatalf("handle(NDEATH): %v", err)
		}
		if _, ok := v.values[seriesKey("g", "n1", "devA", "a")]; ok {
			t.Fatal("NDEATH did not drop n1/devA")
		}
		if _, ok := v.values[seriesKey("g", "n1", "devB", "b")]; ok {
			t.Fatal("NDEATH did not drop n1/devB")
		}
		if _, ok := v.values[seriesKey("g", "n2", "devA", "c")]; !ok {
			t.Fatal("NDEATH dropped a series of another node")
		}
	})

	t.Run("births leave series untouched", func(t *testing.T) {
		v := seed(t)
		for _, topic := range []string{"spBv1.0/g/NBIRTH/n1", "spBv1.0/g/DBIRTH/n1/devA"} {
			if err := v.handle(topic, nil); err != nil {
				t.Fatalf("handle(%s): %v", topic, err)
			}
		}
		if len(v.values) != 3 {
			t.Fatalf("births changed series: len=%d, want 3", len(v.values))
		}
	})

	t.Run("node-level death with a device part is rejected", func(t *testing.T) {
		v := seed(t)
		if err := v.handle("spBv1.0/g/NDEATH/n1/devA", nil); err == nil {
			t.Fatal("five-part NDEATH accepted")
		}
		if len(v.values) != 3 {
			t.Fatalf("invalid NDEATH changed series: len=%d, want 3", len(v.values))
		}
	})
}

func TestSeriesCapLogsRejection(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	v := newSamples(2)
	for i := 0; i < 5; i++ {
		payload := marshalPayload(t, &pb.Payload_Metric{
			Name:     ptr(fmt.Sprintf("series%d", i)),
			Datatype: ptr(spTypeUInt64),
			Value:    &pb.Payload_Metric_LongValue{LongValue: uint64(i)},
		})
		if err := numeric(fmt.Sprintf("spBv1.0/g/DDATA/n/device%d", i), payload, v); err != nil {
			t.Fatal(err)
		}
	}
	if len(v.values) != 2 {
		t.Fatalf("series count = %d, want cap 2", len(v.values))
	}
	if !strings.Contains(logs.String(), "series cap 2 reached") {
		t.Fatalf("cap rejection was not logged; log = %q", logs.String())
	}
}

func TestSeriesCapBoundsFlood(t *testing.T) {
	const max = 7
	v := newSamples(max)
	for i := 0; i < 500; i++ {
		payload := marshalPayload(t, &pb.Payload_Metric{
			Name:     ptr(fmt.Sprintf("series%d", i)),
			Datatype: ptr(spTypeUInt64),
			Value:    &pb.Payload_Metric_LongValue{LongValue: uint64(i)},
		})
		topic := fmt.Sprintf("spBv1.0/g/DDATA/n/device%d", i)
		if err := numeric(topic, payload, v); err != nil {
			t.Fatal(err)
		}
	}
	if len(v.values) != max {
		t.Fatalf("series count = %d under flood, want cap %d", len(v.values), max)
	}
	// Updating a retained series still works once the cap is reached.
	update := marshalPayload(t, &pb.Payload_Metric{
		Name:     ptr("series0"),
		Datatype: ptr(spTypeUInt64),
		Value:    &pb.Payload_Metric_LongValue{LongValue: 999},
	})
	if err := numeric("spBv1.0/g/DDATA/n/device0", update, v); err != nil {
		t.Fatal(err)
	}
	if got := v.values[seriesKey("g", "n", "device0", "series0")].value; got != 999 {
		t.Fatalf("retained series value = %v, want 999", got)
	}
}

func TestExportNameSanitisesAnySparkplugName(t *testing.T) {
	weird := "Temp \"x\" \\ y\nz.m/s"
	got := exportName(weird)
	const want = "lgb_sparkplug_Temp__x____y_z_m_s"
	if got != want {
		t.Fatalf("exportName(%q) = %q, want %q", weird, got, want)
	}
}

func TestMetricsContentTypeEscapingAndSanitisation(t *testing.T) {
	v := newSamples(0)
	v.ingest(`gr\p"q`+"\nx", "n1", `dev"1`, []*pb.Payload_Metric{{
		Name:     ptr("Temp \"x\" \\ y\nz.m/s"),
		Datatype: ptr(spTypeDouble),
		Value:    &pb.Payload_Metric_DoubleValue{DoubleValue: 1.25},
	}})

	rec := httptest.NewRecorder()
	(&bridge{values: v}).metrics(rec, httptest.NewRequest("GET", "/metrics", nil))

	if got := rec.Header().Get("Content-Type"); got != metricsContentType {
		t.Fatalf("Content-Type = %q, want %q", got, metricsContentType)
	}
	body := rec.Body.String()
	const wantSample = `lgb_sparkplug_Temp__x____y_z_m_s{group="gr\\p\"q\nx",node="n1",device="dev\"1",metric="Temp \"x\" \\ y\nz.m/s"} 1.25`
	if !strings.Contains(body, wantSample) {
		t.Fatalf("metrics body missing escaped/sanitised sample:\nwant substring: %s\ngot:\n%s", wantSample, body)
	}
	if !strings.Contains(body, "# TYPE lgb_sparkplug_Temp__x____y_z_m_s gauge\n") {
		t.Fatalf("metrics body missing TYPE line:\n%s", body)
	}
	if !strings.Contains(body, "# HELP lgb_sparkplug_Temp__x____y_z_m_s ") {
		t.Fatalf("metrics body missing HELP line:\n%s", body)
	}
	// A raw newline inside a label value would split the sample over extra lines.
	if got := strings.Count(body, "\n"); got != 3 {
		t.Fatalf("metrics body has %d newlines, want 3:\n%s", got, body)
	}
}

func TestMetricsOutputIsSortedAndStable(t *testing.T) {
	v := newSamples(0)
	double := func(dst *samples, device, metric string, value float64) {
		payload := marshalPayload(t, &pb.Payload_Metric{
			Name:     ptr(metric),
			Datatype: ptr(spTypeDouble),
			Value:    &pb.Payload_Metric_DoubleValue{DoubleValue: value},
		})
		if err := numeric("spBv1.0/g/DDATA/n1/"+device, payload, dst); err != nil {
			t.Fatal(err)
		}
	}
	// Insert in reverse order so a sorted render is not accidental.
	double(v, "d1", "Zulu", 18.5)
	double(v, "d1", "Alpha", 2)
	double(v, "d0", "Alpha", 3)

	const want = `# HELP lgb_sparkplug_Alpha Latest numeric value published by LGB over Sparkplug B.
# TYPE lgb_sparkplug_Alpha gauge
lgb_sparkplug_Alpha{group="g",node="n1",device="d0",metric="Alpha"} 3
lgb_sparkplug_Alpha{group="g",node="n1",device="d1",metric="Alpha"} 2
# HELP lgb_sparkplug_Zulu Latest numeric value published by LGB over Sparkplug B.
# TYPE lgb_sparkplug_Zulu gauge
lgb_sparkplug_Zulu{group="g",node="n1",device="d1",metric="Zulu"} 18.5
`
	var first, second bytes.Buffer
	v.writeMetrics(&first)
	v.writeMetrics(&second)
	if first.String() != want {
		t.Fatalf("metrics output:\n%s\nwant:\n%s", first.String(), want)
	}
	if first.String() != second.String() {
		t.Fatal("metrics output is not stable across scrapes")
	}
}

// --- fake paho.Client, used to prove the reconnect wiring without a broker ---

type fakeToken struct {
	err      error
	timedOut bool
}

func (t fakeToken) Wait() bool                     { return !t.timedOut }
func (t fakeToken) WaitTimeout(time.Duration) bool { return !t.timedOut }
func (t fakeToken) Done() <-chan struct{}          { ch := make(chan struct{}); close(ch); return ch }
func (t fakeToken) Error() error                   { return t.err }

type fakeMessage struct {
	topic   string
	payload []byte
}

func (m fakeMessage) Duplicate() bool   { return false }
func (m fakeMessage) Qos() byte         { return 0 }
func (m fakeMessage) Retained() bool    { return false }
func (m fakeMessage) Topic() string     { return m.topic }
func (m fakeMessage) MessageID() uint16 { return 0 }
func (m fakeMessage) Payload() []byte   { return m.payload }
func (m fakeMessage) Ack()              {}

type fakeClient struct {
	mu       sync.Mutex
	err      error
	timedOut bool
	topics   []string
	handlers map[string]paho.MessageHandler
}

func newFakeClient() *fakeClient {
	return &fakeClient{handlers: map[string]paho.MessageHandler{}}
}

func (c *fakeClient) IsConnected() bool      { return true }
func (c *fakeClient) IsConnectionOpen() bool { return true }
func (c *fakeClient) Connect() paho.Token    { return fakeToken{err: c.err} }
func (c *fakeClient) Disconnect(uint)        {}
func (c *fakeClient) Publish(string, byte, bool, interface{}) paho.Token {
	return fakeToken{}
}
func (c *fakeClient) Subscribe(topic string, _ byte, cb paho.MessageHandler) paho.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.topics = append(c.topics, topic)
	c.handlers[topic] = cb
	return fakeToken{err: c.err, timedOut: c.timedOut}
}
func (c *fakeClient) SubscribeMultiple(filters map[string]byte, cb paho.MessageHandler) paho.Token {
	for topic := range filters {
		c.Subscribe(topic, 0, cb)
	}
	return fakeToken{err: c.err}
}
func (c *fakeClient) Unsubscribe(...string) paho.Token     { return fakeToken{} }
func (c *fakeClient) AddRoute(string, paho.MessageHandler) {}
func (c *fakeClient) OptionsReader() paho.ClientOptionsReader {
	return paho.NewOptionsReader(paho.NewClientOptions())
}

func (c *fakeClient) subscribedTopics() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.topics...)
}

func (c *fakeClient) handler(topic string) paho.MessageHandler {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handlers[topic]
}

func TestOnConnectSubscribesToDDATA(t *testing.T) {
	b := &bridge{values: newSamples(0)}
	c := newFakeClient()
	b.onConnect(c)

	found := false
	for _, topic := range c.subscribedTopics() {
		if topic == "spBv1.0/+/DDATA/+/+" {
			found = true
		}
	}
	if !found {
		t.Fatalf("OnConnect did not subscribe to DDATA; subscriptions = %v", c.subscribedTopics())
	}

	// The handler registered for DDATA must decode into the shared store.
	h := c.handler("spBv1.0/+/DDATA/+/+")
	if h == nil {
		t.Fatal("no handler registered for the DDATA filter")
	}
	payload := marshalPayload(t, &pb.Payload_Metric{Name: ptr("Temperature"), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 21.5}})
	h(c, fakeMessage{topic: "spBv1.0/g/DDATA/n/d", payload: payload})
	if got := b.values.values[seriesKey("g", "n", "d", "Temperature")].value; got != 21.5 {
		t.Fatalf("handler stored %v, want 21.5", got)
	}
}

func TestOnConnectRetriesFailedSubscribe(t *testing.T) {
	b := &bridge{values: newSamples(0)}
	c := newFakeClient()
	c.err = errors.New("broker unavailable")

	b.onConnect(c) // must log, not panic
	first := len(c.subscribedTopics())
	if first == 0 {
		t.Fatal("OnConnect issued no subscription attempt")
	}
	b.onConnect(c) // a later connect retries every filter
	if got := len(c.subscribedTopics()); got != first*2 {
		t.Fatalf("after a failed connect, second OnConnect issued %d subscriptions, want %d", got, first*2)
	}
}

func TestOnConnectLogsSubscribeTimeout(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	b := &bridge{values: newSamples(0)}
	c := newFakeClient()
	c.timedOut = true

	b.onConnect(c) // must log the missing SUBACK, not block or panic

	if got := len(c.subscribedTopics()); got != len(subscriptions) {
		t.Fatalf("a timed-out SUBACK stopped replay: %d of %d filters subscribed", got, len(subscriptions))
	}
	if !strings.Contains(logs.String(), "no SUBACK after") {
		t.Fatalf("subscribe timeout was not logged; log = %q", logs.String())
	}
}

func TestOnConnectSubscribesToNodeLifecycleFilters(t *testing.T) {
	b := &bridge{values: newSamples(0)}
	c := newFakeClient()
	b.onConnect(c)

	// Node-level lifecycle messages are four-part, so their filters are too.
	for _, want := range []string{"spBv1.0/+/NBIRTH/+", "spBv1.0/+/NDEATH/+"} {
		found := false
		for _, topic := range c.subscribedTopics() {
			if topic == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("OnConnect did not subscribe to %q; subscriptions = %v", want, c.subscribedTopics())
		}
	}

	// onConnect clears retained series, so seed after the replay: the series
	// must be dropped by the NDEATH handler under test, not by the reconnect.
	for _, d := range []struct{ device, metric string }{{"devA", "a"}, {"devB", "b"}} {
		payload := marshalPayload(t, &pb.Payload_Metric{Name: ptr(d.metric), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 1}})
		if err := numeric("spBv1.0/g/DDATA/n1/"+d.device, payload, b.values); err != nil {
			t.Fatal(err)
		}
	}

	h := c.handler("spBv1.0/+/NDEATH/+")
	if h == nil {
		t.Fatal("no handler registered for the NDEATH filter")
	}
	// The real LWT is four-part: spBv1.0/<group>/NDEATH/<node>.
	h(c, fakeMessage{topic: "spBv1.0/g/NDEATH/n1"})
	if len(b.values.values) != 0 {
		t.Fatalf("spec-shaped NDEATH left %d series, want 0", len(b.values.values))
	}
}

func TestOnConnectClearsStaleSeries(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	b := &bridge{values: newSamples(0)}
	for _, device := range []string{"devA", "devB"} {
		payload := marshalPayload(t, &pb.Payload_Metric{Name: ptr("Temperature"), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 21.5}})
		if err := numeric("spBv1.0/g/DDATA/n1/"+device, payload, b.values); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(b.values.values); got != 2 {
		t.Fatalf("seeded %d series, want 2", got)
	}

	// A device that died while the bridge was disconnected cannot be told
	// apart from a live one, so a reconnect must start from an empty map.
	c := newFakeClient()
	b.onConnect(c)
	if got := len(b.values.values); got != 0 {
		t.Fatalf("reconnect left %d stale series, want 0", got)
	}
	if !strings.Contains(logs.String(), "discarded 2 retained series") {
		t.Fatalf("reconnect did not log the discarded series; log = %q", logs.String())
	}

	// Fresh data published after the reconnect still populates the map.
	h := c.handler("spBv1.0/+/DDATA/+/+")
	if h == nil {
		t.Fatal("no handler registered for the DDATA filter")
	}
	payload := marshalPayload(t, &pb.Payload_Metric{Name: ptr("Temperature"), Datatype: ptr(spTypeDouble), Value: &pb.Payload_Metric_DoubleValue{DoubleValue: 42}})
	h(c, fakeMessage{topic: "spBv1.0/g/DDATA/n1/devA", payload: payload})
	if got := b.values.values[seriesKey("g", "n1", "devA", "Temperature")].value; got != 42 {
		t.Fatalf("post-reconnect value = %v, want 42", got)
	}
	if got := len(b.values.values); got != 1 {
		t.Fatalf("post-reconnect series count = %d, want 1", got)
	}
}

func TestOnMessageBoundsInvalidLog(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	b := &bridge{values: newSamples(0)}
	c := newFakeClient()
	const total = 2500
	for i := 0; i < total; i++ {
		if i%2 == 0 {
			b.onMessage(c, fakeMessage{topic: "spBv9.0/g/DDATA/n/d"})
		} else {
			b.onMessage(c, fakeMessage{topic: "spBv1.0/g/DDATA/n/d", payload: []byte("not protobuf")})
		}
	}

	if got := len(b.values.values); got != 0 {
		t.Fatalf("invalid messages stored %d series, want 0", got)
	}
	// The first drop and every invalidLogEvery-th drop are logged, not all of
	// them: a buggy publisher can log at most a bounded amount.
	want := 1 + total/invalidLogEvery
	if got := strings.Count(logs.String(), "invalid message(s)"); got != want {
		t.Fatalf("invalid-message log lines = %d, want %d (bounded, not one per message)", got, want)
	}
	if !strings.Contains(logs.String(), fmt.Sprintf("dropped %d invalid message(s)", 2000)) {
		t.Fatalf("running total was not logged; log = %q", logs.String())
	}
}
