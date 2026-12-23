package sparkplug

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/cov"
	"github.com/fgjcarlos/lgb/internal/mqtt"
	"github.com/fgjcarlos/lgb/internal/retry"
	pb "github.com/fgjcarlos/lgb/internal/sparkplug/pb"
	"google.golang.org/protobuf/proto"
)

// DeviceConfig maps a PLC to its Sparkplug metric definitions.
type DeviceConfig struct {
	DeviceID string
	Tags     []TagDef
}

// DevicesFromConfig maps each PLC to a Sparkplug device named after it.
func DevicesFromConfig(plcs []config.PLC) []DeviceConfig {
	devices := make([]DeviceConfig, 0, len(plcs))
	for _, p := range plcs {
		tags := make([]TagDef, 0, len(p.Tags))
		for _, t := range p.Tags {
			tags = append(tags, TagDef{Name: t.Name, SparkplugType: t.Type})
		}
		devices = append(devices, DeviceConfig{DeviceID: p.Name, Tags: tags})
	}
	return devices
}

// publishTimeout bounds each MQTT publish, so an unresponsive broker cannot
// hold pubMu (and a PLC edit waiting for it) forever.
const publishTimeout = 10 * time.Second

// CommandHandler is invoked when a DCMD arrives with a tag write request.
type CommandHandler func(deviceID, tag string, value any)

// EdgeNodeConfig configures the Sparkplug B edge node.
type EdgeNodeConfig struct {
	GroupID      string
	NodeID       string
	Client       mqtt.Client
	Devices      []DeviceConfig
	Log          *slog.Logger
	OnCommand    CommandHandler
	RetryOptions *retry.Options // optional; if nil, defaults to 1s→30s exponential backoff
	// ChangeOnValue publishes DDATA only when a tag value changes beyond its
	// deadband (#60). The filter is reset on every birth so current values
	// are re-sent after NBIRTH/DBIRTH.
	ChangeOnValue bool
	// ChangeOnValueHeartbeat > 0 re-publishes an unchanged value when no DDATA
	// carried that tag within the interval (#122). Ignored without ChangeOnValue.
	ChangeOnValueHeartbeat time.Duration
}

// EdgeNode orchestrates the Sparkplug B lifecycle.
type EdgeNode struct {
	groupID      string
	nodeID       string
	client       mqtt.Client
	log          *slog.Logger
	onCommand    atomic.Pointer[CommandHandler] // read by the MQTT goroutine in handleDCMD
	started      atomic.Bool                    // true between Start and Stop; guards SetCommandHandler
	retryOptions retry.Options

	// pubMu keeps sequence numbers in publish order: births, deaths and DDATA
	// are numbered and published under it. It also guards devices.
	pubMu   sync.Mutex
	devices []DeviceConfig

	sm    StateMachine
	seq   SeqTracker
	bdSeq atomic.Uint64 // incremented on each birth cycle (R69-3)

	cov         *cov.Filter // nil when change-on-value is disabled
	updates     chan TagUpdate
	done        chan struct{}
	reconnectCh chan struct{} // signaled by onConnectionLost; reconnect goroutine listens
	wg          sync.WaitGroup
}

// NewEdgeNode creates an EdgeNode from the given configuration.
func NewEdgeNode(cfg EdgeNodeConfig) *EdgeNode {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	opts := retry.Options{
		Initial:     time.Second,
		Max:         30 * time.Second,
		MaxAttempts: 0,
	}
	if cfg.RetryOptions != nil {
		opts = *cfg.RetryOptions
	}
	var filter *cov.Filter
	if cfg.ChangeOnValue {
		filter = cov.NewHeartbeatFilter(cfg.ChangeOnValueHeartbeat)
	}
	e := &EdgeNode{
		cov:          filter,
		groupID:      cfg.GroupID,
		nodeID:       cfg.NodeID,
		client:       cfg.Client,
		devices:      cfg.Devices,
		log:          log,
		retryOptions: opts,
		updates:      make(chan TagUpdate, 256),
	}
	if cfg.OnCommand != nil {
		h := cfg.OnCommand
		e.onCommand.Store(&h)
	}
	return e
}

// State returns the current state machine state.
func (e *EdgeNode) State() State {
	return e.sm.State()
}

// Connected reports whether the MQTT client is currently connected to the broker.
func (e *EdgeNode) Connected() bool {
	return e.client.IsConnected()
}

// BdSeq returns the current birth-death sequence counter value (R69-3).
func (e *EdgeNode) BdSeq() uint64 {
	return e.bdSeq.Load()
}

// SetCommandHandler sets the handler for inbound DCMD metric writes.
// It MUST be called before Start (or after Stop): DCMDs can arrive as soon as
// Start subscribes, so a handler wired later would leave a window where writes
// bypass enforcement. Calling it while the node is started is a programming
// error and panics, so a refactor that reorders the wiring fails at the first
// run instead of silently disabling DCMD enforcement. (TWA-DCMD-3.2, #62)
func (e *EdgeNode) SetCommandHandler(h CommandHandler) {
	if e.started.Load() {
		panic("sparkplug: SetCommandHandler called after Start; wire the DCMD handler before Start")
	}
	if h == nil {
		e.onCommand.Store(nil)
		return
	}
	e.onCommand.Store(&h)
}

// Start connects to the MQTT broker, subscribes to NCMD + DCMD, publishes
// NBIRTH + DBIRTH for all devices and transitions to ONLINE. When the broker is
// not reachable yet, Start still succeeds and the reconnect loop keeps trying.
// ctx cancellation is forwarded to the reconnect loop — cancel it to stop
// reconnect attempts before calling Stop (useful in tests).
func (e *EdgeNode) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("sparkplug: start: %w", err)
	}
	e.started.Store(true)
	if e.onCommand.Load() == nil {
		e.log.Warn("sparkplug: no DCMD command handler set; inbound DCMD writes will be dropped")
	}

	e.done = make(chan struct{})
	e.reconnectCh = make(chan struct{}, 1)
	e.client.SetConnectionLost(e.onConnectionLost)

	if err := e.establish(ctx, false); err != nil {
		e.log.Warn("sparkplug: broker not available at startup, retrying in background", slog.String("err", err.Error()))
		e.signalReconnect()
	}

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.publishLoop()
	}()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.reconnectLoop(ctx)
	}()

	return nil
}

// Stop waits for the publisher and reconnect goroutines to exit, then
// publishes DDEATHs → NDEATH → MQTT Disconnect in that order (R69-5). The
// goroutines go first so that no birth or DDATA can follow the NDEATH.
func (e *EdgeNode) Stop() error {
	if e.done != nil {
		close(e.done)
		e.wg.Wait()
		e.done = nil
	}

	e.pubMu.Lock()
	if e.client.IsConnected() {
		for _, dev := range e.devices {
			e.publishDDEATH(dev.DeviceID)
		}
		// NDEATH with current bdSeq (R69-5 — NOT 0; LWT carries 0 per R69-4).
		ndeathData, err := BuildNDEATH(e.bdSeq.Load())
		if err == nil {
			err = e.publish(context.Background(), nodeTopic(e.groupID, e.nodeID, "NDEATH"), 1, ndeathData)
		}
		if err != nil {
			e.log.Warn("sparkplug: NDEATH error", slog.String("err", err.Error()))
		}
	}
	e.sm.Transition(EventDisconnect)
	e.pubMu.Unlock()

	e.client.Disconnect(250)
	e.started.Store(false)
	return nil
}

// Reload replaces the device list with the PLCs in cfg; only cfg.PLCs is used.
// While online, removed devices get a DDEATH and the node is born again with
// the new list; otherwise the next connection publishes it. An unchanged list
// is a no-op.
func (e *EdgeNode) Reload(cfg *config.Config) {
	devices := DevicesFromConfig(cfg.PLCs)

	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	if reflect.DeepEqual(devices, e.devices) {
		return
	}
	old := e.devices
	e.devices = devices
	if e.sm.State() != Online {
		return
	}
	for _, dev := range old {
		if !e.hasDevice(dev.DeviceID) {
			e.publishDDEATH(dev.DeviceID)
		}
	}
	if err := e.publishBirths(context.Background()); err != nil {
		e.log.Error("sparkplug: birth after reload failed", slog.String("err", err.Error()))
	}
}

// hasDevice reports whether id is a current device. The caller holds pubMu.
func (e *EdgeNode) hasDevice(id string) bool {
	for _, dev := range e.devices {
		if dev.DeviceID == id {
			return true
		}
	}
	return false
}

// publish sends one message, bounded by publishTimeout.
func (e *EdgeNode) publish(ctx context.Context, topic string, qos byte, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	return e.client.Publish(ctx, topic, qos, false, data)
}

// publishDDEATH announces that a device is gone. The caller holds pubMu.
func (e *EdgeNode) publishDDEATH(deviceID string) {
	data, err := BuildDDEATH(deviceID, e.seq.Next())
	if err == nil {
		err = e.publish(context.Background(), deviceTopic(e.groupID, e.nodeID, deviceID, "DDEATH"), 1, data)
	}
	if err != nil {
		e.log.Warn("sparkplug: DDEATH error", slog.String("device", deviceID), slog.String("err", err.Error()))
	}
}

// HandleTagUpdate sends a tag update to the publisher goroutine.
// If the edge node is not ONLINE or the channel is full, the update is dropped.
// With ChangeOnValue enabled, updates that do not differ from the last value
// sent for the tag (beyond its deadband) are suppressed; a dropped update does
// not count as sent, so it is retried on the next scan.
func (e *EdgeNode) HandleTagUpdate(u TagUpdate) {
	if e.sm.State() != Online {
		return
	}
	sample := cov.Sample{Key: u.PLCName + "/" + u.Tag, Value: u.Value, Quality: u.Quality, Deadband: u.Deadband}
	e.cov.Offer(sample, func() bool {
		if e.sm.State() != Online {
			return false // went offline meanwhile: not sent
		}
		select {
		case e.updates <- u:
			return true
		default:
			e.log.Warn("sparkplug: tag update channel full, dropping", slog.String("tag", u.Tag))
			return false
		}
	})
}

// establish brings the node online: connect if needed, subscribe to commands,
// then publish the births (subscribing first, so no rebirth request is missed).
// It is the only path to ONLINE, for the first connection and for reconnects.
func (e *EdgeNode) establish(ctx context.Context, resubscribe bool) error {
	e.sm.Transition(EventConnectAttempt)
	if !e.client.IsConnected() {
		if err := e.client.Connect(ctx); err != nil {
			e.sm.Transition(EventConnectFail)
			return err
		}
	}

	// Subscribe to commands exactly once per connection session (R68-1).
	if resubscribe {
		e.unsubscribeCommands(ctx)
	}
	if err := e.subscribeCommands(ctx); err != nil {
		e.log.Warn("sparkplug: command subscribe error", slog.String("err", err.Error()))
	}

	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	if err := e.publishBirths(ctx); err != nil {
		e.sm.Transition(EventConnectFail)
		return err
	}
	return nil
}

// publishBirths publishes NBIRTH + all DBIRTHs and transitions SM to Online.
// Called on every connection, on NCMD rebirth and on Reload; the caller holds
// pubMu. bdSeq is incremented each time (R69-2, R69-3).
func (e *EdgeNode) publishBirths(ctx context.Context) error {
	bdSeqVal := e.bdSeq.Add(1)

	var allTags []TagDef
	for _, dev := range e.devices {
		allTags = append(allTags, dev.Tags...)
	}
	nbirthData, err := BuildNBIRTH(&e.seq, allTags, bdSeqVal)
	if err != nil {
		return fmt.Errorf("sparkplug: NBIRTH encode: %w", err)
	}
	if err := e.publish(ctx, nodeTopic(e.groupID, e.nodeID, "NBIRTH"), 1, nbirthData); err != nil {
		return fmt.Errorf("sparkplug: NBIRTH: %w", err)
	}

	for _, dev := range e.devices {
		dbirthData, err := BuildDBIRTH(dev.DeviceID, map[string]any{}, e.seq.Next())
		if err == nil {
			err = e.publish(ctx, deviceTopic(e.groupID, e.nodeID, dev.DeviceID, "DBIRTH"), 1, dbirthData)
		}
		if err != nil {
			e.log.Error("sparkplug: DBIRTH error", slog.String("device", dev.DeviceID), slog.String("err", err.Error()))
		}
	}

	e.sm.Transition(EventConnectSuccess)
	// Births carry no values, so every tag must be re-sent as DDATA (#60).
	// Reset after going Online: an update recorded as sent while the node was
	// still offline (and then dropped by publishLoop) is forgotten here.
	e.cov.Reset()
	return nil
}

// subscribeCommands subscribes to NCMD and DCMD topics.
// For reconnect paths: call Unsubscribe first to avoid handler accumulation (R68-1).
func (e *EdgeNode) subscribeCommands(ctx context.Context) error {
	ncmdTopic := nodeTopic(e.groupID, e.nodeID, "NCMD")
	if err := e.client.Subscribe(ctx, ncmdTopic, 1, e.handleNCMD); err != nil {
		e.log.Warn("sparkplug: NCMD subscribe error", slog.String("err", err.Error()))
		return err
	}

	dcmdTopic := fmt.Sprintf("spBv1.0/%s/DCMD/%s/+", e.groupID, e.nodeID)
	if err := e.client.Subscribe(ctx, dcmdTopic, 1, e.handleDCMD); err != nil {
		e.log.Warn("sparkplug: DCMD subscribe error", slog.String("err", err.Error()))
		return err
	}
	return nil
}

// unsubscribeCommands drops the command subscriptions before subscribing again
// on a reconnect, to avoid handler accumulation (R68-1). It is safe regardless
// of the CleanSession setting.
func (e *EdgeNode) unsubscribeCommands(ctx context.Context) {
	_ = e.client.Unsubscribe(ctx, nodeTopic(e.groupID, e.nodeID, "NCMD"))
	_ = e.client.Unsubscribe(ctx, fmt.Sprintf("spBv1.0/%s/DCMD/%s/+", e.groupID, e.nodeID))
}

// onConnectionLost is registered with the MQTT client (R69-1).
// It transitions the SM to Offline and signals the reconnect goroutine.
func (e *EdgeNode) onConnectionLost(err error) {
	e.log.Warn("sparkplug: connection lost", slog.String("err", err.Error()))
	e.sm.Transition(EventConnectionLost)

	e.signalReconnect()
}

// signalReconnect wakes the reconnect loop without blocking; one pending
// signal is enough.
func (e *EdgeNode) signalReconnect() {
	select {
	case e.reconnectCh <- struct{}{}:
	default:
	}
}

// reconnectLoop waits for connection-loss signals and re-establishes the
// session with exponential backoff (R69-2).
// outerCtx is the context passed to Start; it controls retry cancellation.
func (e *EdgeNode) reconnectLoop(outerCtx context.Context) {
	// Either outerCtx or Stop aborts an attempt in progress.
	ctx, cancel := context.WithCancel(outerCtx)
	defer cancel()
	done := e.done // Stop clears the field once this loop has returned
	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-e.reconnectCh:
		}
		if e.client.IsConnected() && e.sm.State() == Online {
			continue // stale signal: a previous attempt already recovered
		}

		err := retry.Do(ctx, e.retryOptions, func(ctx context.Context) error {
			err := e.establish(ctx, true)
			if err != nil && ctx.Err() == nil {
				e.log.Warn("sparkplug: connect attempt failed, retrying", slog.String("err", err.Error()))
			}
			return err
		})
		if err != nil {
			// Context cancelled (Stop or outer ctx) — exit.
			return
		}
		e.log.Info("sparkplug: online")
	}
}

func (e *EdgeNode) handleNCMD(_ string, payload []byte) {
	var p pb.Payload
	if err := proto.Unmarshal(payload, &p); err != nil {
		e.log.Warn("sparkplug: NCMD decode error", slog.String("err", err.Error()))
		return
	}
	for _, m := range p.Metrics {
		if m.Name != nil && *m.Name == "Node Control/Rebirth" {
			if v, ok := m.Value.(*pb.Payload_Metric_BooleanValue); ok && v.BooleanValue {
				e.log.Info("sparkplug: rebirth requested via NCMD")
				// Rebirth: republish births only — do NOT resubscribe (R68-1).
				e.pubMu.Lock()
				defer e.pubMu.Unlock()
				if err := e.publishBirths(context.Background()); err != nil {
					e.log.Error("sparkplug: rebirth failed", slog.String("err", err.Error()))
				}
				return
			}
		}
	}
}

func (e *EdgeNode) handleDCMD(topic string, payload []byte) {
	hp := e.onCommand.Load()
	if hp == nil {
		return
	}
	onCommand := *hp

	// Extract device ID from topic: spBv1.0/{group}/DCMD/{node}/{device}
	parts := strings.Split(topic, "/")
	if len(parts) < 5 {
		return
	}
	deviceID := parts[4]

	var p pb.Payload
	if err := proto.Unmarshal(payload, &p); err != nil {
		e.log.Warn("sparkplug: DCMD decode error", slog.String("device", deviceID), slog.String("err", err.Error()))
		return
	}

	for _, m := range p.Metrics {
		if m.Name == nil {
			continue
		}
		val := DecodeMetricValue(m)
		if val == nil {
			continue
		}
		onCommand(deviceID, *m.Name, val)
	}
}

func (e *EdgeNode) publishLoop() {
	for {
		select {
		case <-e.done:
			return
		case u := <-e.updates:
			e.publishUpdate(u)
		}
	}
}

// publishUpdate sends one DDATA. Updates of a device that has no DBIRTH (its
// PLC was just removed) are dropped, as Sparkplug requires.
func (e *EdgeNode) publishUpdate(u TagUpdate) {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	if e.sm.State() != Online || !e.hasDevice(u.PLCName) {
		return
	}
	data, err := BuildDDATA([]TagUpdate{u}, e.seq.Next())
	if err != nil {
		e.log.Warn("sparkplug: DDATA encode error", slog.String("tag", u.Tag), slog.String("err", err.Error()))
		return
	}
	if err := e.publish(context.Background(), deviceTopic(e.groupID, e.nodeID, u.PLCName, "DDATA"), 0, data); err != nil {
		e.log.Warn("sparkplug: DDATA publish error", slog.String("tag", u.Tag), slog.String("err", err.Error()))
	}
}

func nodeTopic(group, node, verb string) string {
	return fmt.Sprintf("spBv1.0/%s/%s/%s", group, verb, node)
}

func deviceTopic(group, node, device, verb string) string {
	return fmt.Sprintf("spBv1.0/%s/%s/%s/%s", group, verb, node, device)
}
