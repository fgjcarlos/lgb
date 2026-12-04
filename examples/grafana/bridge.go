// Command bridge decodes LGB's named numeric Sparkplug DDATA metrics for Prometheus.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	pb "github.com/fgjcarlos/lgb/internal/sparkplug/pb"
	"google.golang.org/protobuf/proto"
)

// Sparkplug B datatype enum values, as defined by the Sparkplug specification
// (Payload.Metric.datatype). Naming them keeps the decode switch readable and
// makes a mistaken bare integer obvious in review.
const (
	spTypeInt8   uint32 = 1
	spTypeInt16  uint32 = 2
	spTypeInt32  uint32 = 3
	spTypeInt64  uint32 = 4
	spTypeUInt8  uint32 = 5
	spTypeUInt16 uint32 = 6
	spTypeUInt32 uint32 = 7
	spTypeUInt64 uint32 = 8
	spTypeFloat  uint32 = 9
	spTypeDouble uint32 = 10
)

// Sparkplug B message types consumed by the bridge.
const (
	msgNBIRTH = "NBIRTH"
	msgNDEATH = "NDEATH"
	msgDBIRTH = "DBIRTH"
	msgDDATA  = "DDATA"
	msgDDEATH = "DDEATH"
)

const (
	// topicNamespace is the fixed Sparkplug B topic prefix.
	topicNamespace = "spBv1.0"
	// metricsContentType is the Prometheus text exposition format version 0.0.4.
	metricsContentType = "text/plain; version=0.0.4; charset=utf-8"
	// metricPrefix is prepended to every sanitised Sparkplug metric name so the
	// exported name always starts with a valid Prometheus metric-name character
	// and stays identifiable.
	metricPrefix = "lgb_sparkplug_"
	// defaultMaxSeries bounds the number of series retained in memory so a
	// churning device set cannot grow the map without limit.
	defaultMaxSeries = 10000
	// overflowLogEvery rate-limits the "series cap reached" log so a flood is
	// observable without itself flooding the log.
	overflowLogEvery = 1000
	// subscribeTimeout bounds how long onConnect waits for a SUBACK. Paho runs
	// OnConnect in its own goroutine, so blocking forever here would silently
	// wedge every remaining subscription and the retry path.
	subscribeTimeout = 5 * time.Second
	// invalidLogEvery rate-limits the "invalid message" log so a publisher
	// sending malformed payloads cannot flood the log: the first drop and then
	// every invalidLogEvery-th drop are reported.
	invalidLogEvery = 1000
)

// subscriptions are the topic filters replayed from the OnConnect handler. The
// DDATA filter is the bridge's data path. Sparkplug B uses two topic shapes:
// node-level messages (NBIRTH, NDEATH) are four-part
// spBv1.0/<group>/<message type>/<node>, while device-level messages (DBIRTH,
// DDEATH, DDATA) are five-part spBv1.0/<group>/<message type>/<node>/<device>.
var subscriptions = []string{
	"spBv1.0/+/DDATA/+/+",
	"spBv1.0/+/DBIRTH/+/+",
	"spBv1.0/+/DDEATH/+/+",
	"spBv1.0/+/NBIRTH/+",
	"spBv1.0/+/NDEATH/+",
}

type sample struct {
	group, node, device, metric string
	value                       float64
}

type samples struct {
	sync.RWMutex
	values map[string]sample
	// max bounds len(values); 0 means defaultMaxSeries.
	max int
	// rejected counts new series dropped because the cap was reached, so the
	// overflow can be logged at a bounded cadence.
	rejected int
}

func newSamples(max int) *samples {
	return &samples{values: map[string]sample{}, max: max}
}

func (s *samples) limit() int {
	if s.max <= 0 {
		return defaultMaxSeries
	}
	return s.max
}

func seriesKey(group, node, device, metric string) string {
	return strings.Join([]string{group, node, device, metric}, "\x00")
}

// parseTopic validates a Sparkplug B topic: either the four-part node-level
// shape spBv1.0/<group>/<message type>/<node> or the five-part device-level
// shape spBv1.0/<group>/<message type>/<node>/<device>. Empty components are
// rejected so no series can be stored under empty label values.
func parseTopic(topic string) ([]string, error) {
	parts := strings.Split(topic, "/")
	if len(parts) != 4 && len(parts) != 5 {
		return nil, fmt.Errorf("unexpected Sparkplug topic %q", topic)
	}
	if parts[0] != topicNamespace {
		return nil, fmt.Errorf("unexpected Sparkplug topic %q", topic)
	}
	for _, p := range parts[1:] {
		if p == "" {
			return nil, fmt.Errorf("unexpected Sparkplug topic %q", topic)
		}
	}
	return parts, nil
}

func brokerAddress(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ssl" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("MQTT_BROKER must be ssl://hostname[:port] without userinfo")
	}
	return u, nil
}

// numeric decodes a DDATA payload and stores every named, non-null, numeric
// metric. Datatype 8 (UInt64) is decoded through uint64 so values above
// math.MaxInt64 stay non-negative; all values are then held as float64, which
// represents integers above 2^53 only approximately (see the README).
func numeric(topic string, payload []byte, values *samples) error {
	parts, err := parseTopic(topic)
	if err != nil {
		return err
	}
	if len(parts) != 5 || parts[2] != msgDDATA {
		return fmt.Errorf("unexpected Sparkplug topic %q", topic)
	}
	var p pb.Payload
	if err := proto.Unmarshal(payload, &p); err != nil {
		return err
	}
	values.ingest(parts[1], parts[3], parts[4], p.GetMetrics())
	return nil
}

// Sparkplug B stores every 8-, 16- and 32-bit integer in a uint32 field
// (Payload.Metric.int_value), so a narrower signed value must be range-checked
// before the cast. A value that does not fit is malformed and is skipped rather
// than silently wrapped: Int8 with IntValue=300 must not export 44.
const (
	int8SignExtend  uint32 = 0xFFFFFF80 // int8(-128) widened through a uint32
	int16SignExtend uint32 = 0xFFFF8000 // int16(-32768) widened through a uint32
)

// narrowInt reports raw as an int when it encodes a value of the requested
// width without truncation: either the plain non-negative value or the
// sign-extended negative form that LGB itself publishes (int8 -12 arrives as
// 0xFFFFFFF4). maxVal is the width's largest positive value and minExtension
// the uint32 form of its smallest negative value.
func narrowInt(raw, maxVal, minExtension uint32) (int64, bool) {
	if raw <= maxVal || raw >= minExtension {
		return int64(int32(raw)), true
	}
	return 0, false
}

// decodeValue returns the metric's numeric value when its datatype is numeric
// and its value oneof matches that datatype. A nil datatype, a non-numeric
// datatype, a mismatched value type, or a value outside its datatype's range
// reports false so the metric is skipped.
func decodeValue(m *pb.Payload_Metric) (float64, bool) {
	if m.Datatype == nil {
		return 0, false
	}
	switch *m.Datatype {
	case spTypeInt8:
		if v, ok := m.GetValue().(*pb.Payload_Metric_IntValue); ok {
			if n, fits := narrowInt(v.IntValue, math.MaxInt8, int8SignExtend); fits {
				return float64(n), true
			}
		}
	case spTypeInt16:
		if v, ok := m.GetValue().(*pb.Payload_Metric_IntValue); ok {
			if n, fits := narrowInt(v.IntValue, math.MaxInt16, int16SignExtend); fits {
				return float64(n), true
			}
		}
	case spTypeInt32:
		// Every uint32 is a valid int32 two's-complement value, so the cast is
		// exact and no range check is needed.
		if v, ok := m.GetValue().(*pb.Payload_Metric_IntValue); ok {
			return float64(int32(v.IntValue)), true
		}
	case spTypeInt64:
		if v, ok := m.GetValue().(*pb.Payload_Metric_LongValue); ok {
			return float64(int64(v.LongValue)), true
		}
	case spTypeUInt8, spTypeUInt16, spTypeUInt32:
		if v, ok := m.GetValue().(*pb.Payload_Metric_IntValue); ok {
			return float64(v.IntValue), true
		}
	case spTypeUInt64:
		if v, ok := m.GetValue().(*pb.Payload_Metric_LongValue); ok {
			return float64(v.LongValue), true
		}
	case spTypeFloat:
		if v, ok := m.GetValue().(*pb.Payload_Metric_FloatValue); ok {
			return float64(v.FloatValue), true
		}
	case spTypeDouble:
		if v, ok := m.GetValue().(*pb.Payload_Metric_DoubleValue); ok {
			return v.DoubleValue, true
		}
	}
	return 0, false
}

// ingest stores the numeric metrics of one device, applying the series cap to
// new keys while still allowing updates to series already retained. New keys
// rejected by the cap are counted and logged at a bounded cadence so a full
// map does not silently black-hole live data.
func (s *samples) ingest(group, node, device string, metrics []*pb.Payload_Metric) {
	s.Lock()
	rejected := 0
	for _, m := range metrics {
		name := m.GetName()
		if name == "" || m.GetIsNull() {
			continue
		}
		value, ok := decodeValue(m)
		if !ok {
			continue
		}
		key := seriesKey(group, node, device, name)
		if _, exists := s.values[key]; !exists && len(s.values) >= s.limit() {
			rejected++
			continue
		}
		s.values[key] = sample{group: group, node: node, device: device, metric: name, value: value}
	}
	prev := s.rejected
	s.rejected += rejected
	total := s.rejected
	s.Unlock()

	if rejected > 0 && (prev == 0 || total/overflowLogEvery > prev/overflowLogEvery) {
		log.Printf("bridge: series cap %d reached; rejected %d new series in total", s.limit(), total)
	}
}

// drop removes every series of the given device, used for DDEATH.
func (s *samples) drop(group, node, device string) {
	s.Lock()
	defer s.Unlock()
	for key, v := range s.values {
		if v.group == group && v.node == node && v.device == device {
			delete(s.values, key)
		}
	}
}

// dropNode removes every series of the given edge node across all its devices,
// used for NDEATH: a node-level death means every device reporting through it
// is gone (the four-part spBv1.0/<group>/NDEATH/<node> topic carries no device).
func (s *samples) dropNode(group, node string) {
	s.Lock()
	defer s.Unlock()
	for key, v := range s.values {
		if v.group == group && v.node == node {
			delete(s.values, key)
		}
	}
}

// reset discards every retained series and returns how many were dropped. It is
// used on (re)connect: a death published while the bridge was disconnected is
// lost (Paho's default CleanSession discards the session and LGB publishes
// NDEATH/DDEATH non-retained), so keeping the old map would export frozen
// values as live forever. LGB republishes every tag as DDATA after each birth,
// so live devices refill the map on their own.
func (s *samples) reset() int {
	s.Lock()
	defer s.Unlock()
	n := len(s.values)
	s.values = map[string]sample{}
	s.rejected = 0
	return n
}

// handle dispatches one Sparkplug topic. Device-level messages must use the
// five-part shape: DDATA carries values, DDEATH drops that device's series, and
// DBIRTH only proves liveness. Node-level messages must use the four-part
// shape: NDEATH drops every series of that group and edge node, and NBIRTH only
// proves liveness. Any other shape or message type is rejected so a
// misconfigured filter is visible in the log.
func (s *samples) handle(topic string, payload []byte) error {
	parts, err := parseTopic(topic)
	if err != nil {
		return err
	}
	switch parts[2] {
	case msgDDATA, msgDDEATH, msgDBIRTH:
		if len(parts) != 5 {
			return fmt.Errorf("unexpected Sparkplug topic %q", topic)
		}
		switch parts[2] {
		case msgDDATA:
			return numeric(topic, payload, s)
		case msgDDEATH:
			s.drop(parts[1], parts[3], parts[4])
		}
	case msgNBIRTH, msgNDEATH:
		if len(parts) != 4 {
			return fmt.Errorf("unexpected Sparkplug topic %q", topic)
		}
		if parts[2] == msgNDEATH {
			s.dropNode(parts[1], parts[3])
		}
	default:
		return fmt.Errorf("unexpected Sparkplug message type %q in %q", parts[2], topic)
	}
	return nil
}

// exportName turns any Sparkplug metric name into a valid Prometheus metric
// name: the metricPrefix guarantees a valid leading character and every
// character outside [a-zA-Z0-9_:] becomes an underscore.
func exportName(metric string) string {
	var b strings.Builder
	b.WriteString(metricPrefix)
	for _, r := range metric {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == ':':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// escapeLabel applies the Prometheus exposition escaping rules for label
// values: backslash, double quote and newline.
func escapeLabel(v string) string {
	return labelEscaper.Replace(v)
}

// writeMetrics renders the retained series as Prometheus text exposition. The
// output is sorted by exported metric name and then by labels so repeated
// scrapes are stable, and HELP/TYPE lines are emitted once per metric name.
func (s *samples) writeMetrics(w io.Writer) {
	s.RLock()
	list := make([]sample, 0, len(s.values))
	for _, v := range s.values {
		list = append(list, v)
	}
	s.RUnlock()

	sort.Slice(list, func(i, j int) bool {
		ni, nj := exportName(list[i].metric), exportName(list[j].metric)
		if ni != nj {
			return ni < nj
		}
		if list[i].group != list[j].group {
			return list[i].group < list[j].group
		}
		if list[i].node != list[j].node {
			return list[i].node < list[j].node
		}
		if list[i].device != list[j].device {
			return list[i].device < list[j].device
		}
		return list[i].metric < list[j].metric
	})

	var last string
	for _, v := range list {
		name := exportName(v.metric)
		if name != last {
			fmt.Fprintf(w, "# HELP %s Latest numeric value published by LGB over Sparkplug B.\n", name)
			fmt.Fprintf(w, "# TYPE %s gauge\n", name)
			last = name
		}
		fmt.Fprintf(w, "%s{group=\"%s\",node=\"%s\",device=\"%s\",metric=\"%s\"} %s\n",
			name,
			escapeLabel(v.group), escapeLabel(v.node), escapeLabel(v.device), escapeLabel(v.metric),
			strconv.FormatFloat(v.value, 'g', -1, 64))
	}
}

// bridge ties the retained series to the MQTT client callbacks.
type bridge struct {
	values *samples

	// invalid counts unprocessable messages so their log stays bounded.
	mu      sync.Mutex
	invalid int
}

// onConnect discards every retained series and then replays every subscription.
// Paho calls it after each successful (re)connect, so a broker restart restores
// the lifecycle and DDATA subscriptions without a process restart. The map is
// cleared first because deaths published while disconnected were lost, and the
// clear happens before the first Subscribe so no fresh sample can be discarded.
// A failed or unacknowledged subscribe is logged and retried on the next
// connect rather than panicking.
func (b *bridge) onConnect(c paho.Client) {
	log.Printf("bridge: connected: discarded %d retained series before replaying subscriptions", b.values.reset())
	for _, filter := range subscriptions {
		t := c.Subscribe(filter, 0, b.onMessage)
		if !t.WaitTimeout(subscribeTimeout) {
			log.Printf("bridge: subscribe %s: no SUBACK after %s", filter, subscribeTimeout)
		} else if err := t.Error(); err != nil {
			log.Printf("bridge: subscribe %s: %v", filter, err)
		}
	}
}

// onMessage dispatches one MQTT message. Invalid topics and malformed payloads
// are counted and logged at a bounded cadence, so a buggy publisher cannot
// flood the log, while the first failure and the running total stay visible.
func (b *bridge) onMessage(_ paho.Client, m paho.Message) {
	if err := b.values.handle(m.Topic(), m.Payload()); err != nil {
		b.mu.Lock()
		b.invalid++
		n := b.invalid
		b.mu.Unlock()
		if n == 1 || n%invalidLogEvery == 0 {
			log.Printf("bridge: dropped %d invalid message(s); last: %v", n, err)
		}
	}
}

func (b *bridge) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", metricsContentType)
	b.values.writeMetrics(w)
}

func main() {
	ca, err := os.ReadFile(os.Getenv("MQTT_CA"))
	if err != nil {
		log.Fatalf("read MQTT_CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		log.Fatal("MQTT_CA contains no certificates")
	}
	broker := os.Getenv("MQTT_BROKER") // e.g. ssl://broker.example:8883
	if _, err := brokerAddress(broker); err != nil {
		log.Fatal(err)
	}

	values := newSamples(defaultMaxSeries)
	b := &bridge{values: values}
	opts := paho.NewClientOptions().
		AddBroker(broker).
		SetClientID("lgb-prometheus-readonly").
		SetTLSConfig(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}).
		SetUsername(os.Getenv("MQTT_USER")).
		SetPassword(os.Getenv("MQTT_PASSWORD")).
		SetAutoReconnect(true).
		SetOnConnectHandler(b.onConnect).
		SetConnectionLostHandler(func(_ paho.Client, err error) {
			log.Printf("bridge: MQTT connection lost: %v", err)
		})
	client := paho.NewClient(opts)
	if t := client.Connect(); !t.Wait() || t.Error() != nil {
		log.Fatalf("MQTT connect: %v", t.Error())
	}
	defer client.Disconnect(250)

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", b.metrics)
	if err := http.ListenAndServe("127.0.0.1:9108", mux); err != nil {
		log.Fatalf("HTTP listener: %v", err)
	}
}
