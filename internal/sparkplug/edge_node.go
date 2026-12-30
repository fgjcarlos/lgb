package sparkplug

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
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
	// deadband (#60). A birth resets the filter of the tags it announces, so
	// their current values are also re-sent as DDATA.
	ChangeOnValue bool
	// ChangeOnValueHeartbeat > 0 re-publishes an unchanged value when no DDATA
	// carried that tag within the interval (#122). Ignored without ChangeOnValue.
	ChangeOnValueHeartbeat time.Duration
	// Queue, when set, keeps the changes made while the broker is unreachable
	// and they are published as historical after the next births (#192). The
	// caller closes it after Stop.
	Queue *Queue
	// HistoryDelay is how long the queued changes wait after each connection. A
	// broker keeps nothing for a host that is still reconnecting to it.
	HistoryDelay time.Duration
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
	// are numbered and published under it. It also guards devices and born.
	pubMu   sync.Mutex
	devices []DeviceConfig
	born    map[string]bornDevice // devices alive for the hosts, by ID

	// plcMu guards what the PLC manager reported. It is never held while
	// publishing, so a slow broker does not stop the PLC scans.
	plcMu    sync.Mutex
	sessions map[string]uint64               // connected PLCs: number of the connection
	lastConn uint64                          // last number given in sessions
	values   map[string]map[string]TagUpdate // latest value by PLC and tag

	sm  StateMachine
	seq SeqTracker
	// bdSeq numbers the MQTT session: the will and every NBIRTH of a session
	// carry the same one, so a host can match a death to its birth.
	bdSeq     atomic.Uint64
	nextBdSeq uint64 // for the next connection; used only by establish

	cov         *cov.Filter // nil when change-on-value is disabled
	updates     chan update
	devicesCh   chan struct{} // signaled when a PLC connects or disconnects
	done        chan struct{}
	reconnectCh chan struct{} // signaled by onConnectionLost; reconnect goroutine listens
	wg          sync.WaitGroup

	// Store and forward; queue is nil when disabled.
	queue        *Queue
	historyDelay time.Duration
	offlineCov   *cov.Filter   // picks the changes to queue during an outage
	wake         chan struct{} // signaled when there may be queued changes to send
	epoch        atomic.Uint64 // number of the MQTT connection
	ctx          context.Context
	cancel       context.CancelFunc // ends a confirmation in flight
	// The following are guarded by pubMu.
	unconfirmed    []change // published, waiting for an answer of the broker
	maxUnconfirmed int
	lastForgotten  time.Time // last warning about that bound
	removed        uint64    // entries ever removed from the front of unconfirmed
	lastRow        uint64    // position of the newest unconfirmed queue row
	sentEpoch      uint64    // connection unconfirmed was published on
	page           []change  // queued changes of pageDevice still to publish
	pageDevice     string
	backlog        bool      // the queue may have changes to send
	historyFrom    time.Time // when the queued changes may be sent
	stalled        bool      // something failed: wait for the next tick
	confirming     bool
	confirmAgain   bool
	settling       bool    // confirmed rows are being deleted
	undeleted      []int64 // confirmed rows whose deletion failed
}

// update is a tag update on its way to the publisher.
type update struct {
	TagUpdate
	offline bool // captured while the node was not online: goes to the queue
}

// bornDevice is a device with a DBIRTH and no DDEATH since.
type bornDevice struct {
	session uint64            // PLC connection the DBIRTH belongs to
	tags    map[string]TagDef // metrics it announced: the only ones DDATA may carry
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
		updates:      make(chan update, 4096),
		devicesCh:    make(chan struct{}, 1),
		born:         make(map[string]bornDevice),
		sessions:     make(map[string]uint64),
		values:       make(map[string]map[string]TagUpdate),
		queue:        cfg.Queue,
		historyDelay: cfg.HistoryDelay,
		wake:         make(chan struct{}, 1),

		maxUnconfirmed: maxUnconfirmed,
	}
	if cfg.Queue != nil {
		e.offlineCov = cov.NewHeartbeatFilter(0)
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

// BdSeq returns the birth-death sequence number of the current MQTT session.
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
// NBIRTH + DBIRTH of the connected PLCs and transitions to ONLINE. When the
// broker is not reachable yet, Start still succeeds and the reconnect loop keeps trying.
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
	e.ctx, e.cancel = context.WithCancel(context.Background())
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
// goroutines go first so that no birth or DDATA can follow the NDEATH. With a
// queue, what the broker may not have is stored.
func (e *EdgeNode) Stop() error {
	if e.done != nil {
		e.cancel()
		close(e.done)
		e.wg.Wait()
		e.done = nil
	}

	e.pubMu.Lock()
	e.saveUpdates()
	acked := false
	if e.client.IsConnected() {
		for _, dev := range e.devices {
			e.publishDDEATH(dev.DeviceID)
		}
		// A clean disconnect makes the broker discard the will, so publish it.
		ndeathData, err := BuildNDEATH(e.bdSeq.Load())
		if err == nil {
			err = e.publish(context.Background(), nodeTopic(e.groupID, e.nodeID, "NDEATH"), 1, ndeathData)
		}
		if err != nil {
			e.log.Warn("sparkplug: NDEATH error", slog.String("err", err.Error()))
		}
		acked = err == nil
	}
	if e.queue != nil {
		e.checkConnection()
		if acked {
			e.confirmAll()
		} else {
			e.requeue()
		}
	}
	e.sm.Transition(EventDisconnect)
	e.pubMu.Unlock()

	e.client.Disconnect(250)
	e.started.Store(false)
	return nil
}

// Reload replaces the device list with the PLCs in cfg; only cfg.PLCs is used.
// Removed devices get a DDEATH. New and changed ones are born when the PLC
// manager, reloaded after this node, reports their connection.
func (e *EdgeNode) Reload(cfg *config.Config) {
	devices := DevicesFromConfig(cfg.PLCs)
	e.discardRemoved(devices) // before pubMu: deleting must not delay live values
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	old := e.devices
	e.devices = devices
	if e.sm.State() != Online {
		return
	}
	for _, dev := range old {
		if !slices.ContainsFunc(e.devices, func(d DeviceConfig) bool { return d.DeviceID == dev.DeviceID }) {
			e.publishDDEATH(dev.DeviceID)
		}
	}
}

// HandlePLCConnection records that a PLC connected or disconnected; its DBIRTH
// or DDEATH follows from the publisher goroutine. Report a connection after the
// first scan, so the DBIRTH carries values. It never blocks.
func (e *EdgeNode) HandlePLCConnection(plcName string, connected bool) {
	e.plcMu.Lock()
	if connected {
		e.lastConn++
		e.sessions[plcName] = e.lastConn
	} else {
		delete(e.sessions, plcName)
		delete(e.values, plcName)
	}
	e.plcMu.Unlock()

	select {
	case e.devicesCh <- struct{}{}:
	default: // one pending signal is enough
	}
}

// session returns the number of the current connection of a PLC, 0 if none.
func (e *EdgeNode) session(plcName string) uint64 {
	e.plcMu.Lock()
	defer e.plcMu.Unlock()
	return e.sessions[plcName]
}

// syncDevices publishes the births and deaths needed for the hosts to see the
// PLCs as they are now. A PLC that reconnected gets both.
func (e *EdgeNode) syncDevices() {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	if e.sm.State() != Online {
		return // the next connection publishes them
	}
	for _, dev := range e.devices {
		session := e.session(dev.DeviceID)
		if e.born[dev.DeviceID].session == session {
			continue
		}
		e.publishDDEATH(dev.DeviceID)
		if session != 0 {
			e.publishDBIRTH(context.Background(), dev, session)
		}
	}
}

// publish sends one message, bounded by publishTimeout.
func (e *EdgeNode) publish(ctx context.Context, topic string, qos byte, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	return e.client.Publish(ctx, topic, qos, false, data)
}

// publishDBIRTH announces a device with its tags and their current values. The
// caller holds pubMu.
func (e *EdgeNode) publishDBIRTH(ctx context.Context, dev DeviceConfig, session uint64) {
	e.plcMu.Lock()
	values := maps.Clone(e.values[dev.DeviceID])
	e.plcMu.Unlock()

	data, err := BuildDBIRTH(dev.Tags, values, e.seq.Next())
	if err == nil {
		err = e.publish(ctx, deviceTopic(e.groupID, e.nodeID, dev.DeviceID, "DBIRTH"), 0, data)
	}
	if err != nil {
		e.log.Error("sparkplug: DBIRTH error", slog.String("device", dev.DeviceID), slog.String("err", err.Error()))
		return
	}

	tags := make(map[string]TagDef, len(dev.Tags))
	for _, tag := range dev.Tags {
		tags[tag.Name] = tag
	}
	e.born[dev.DeviceID] = bornDevice{session: session, tags: tags}
	e.backlog = true
	e.signalWake()
	// Consumers that ignore births still need every value as DDATA (#60). This
	// also forgets updates recorded as sent but dropped for lack of a birth.
	for _, tag := range dev.Tags {
		e.cov.Forget(covKey(dev.DeviceID, tag.Name))
	}
}

// publishDDEATH announces that a device is gone, unless it was not born. The
// caller holds pubMu.
func (e *EdgeNode) publishDDEATH(deviceID string) {
	if _, ok := e.born[deviceID]; !ok {
		return
	}
	delete(e.born, deviceID)
	data, err := BuildDDEATH(deviceID, e.seq.Next())
	if err == nil {
		err = e.publish(context.Background(), deviceTopic(e.groupID, e.nodeID, deviceID, "DDEATH"), 0, data)
	}
	if err != nil {
		e.log.Warn("sparkplug: DDEATH error", slog.String("device", deviceID), slog.String("err", err.Error()))
	}
}

// HandleTagUpdate sends a tag update to the publisher goroutine. It never
// touches the disk or pubMu, so a PLC scan cannot be delayed.
// The value is always kept for the next DBIRTH. While the edge node is not
// ONLINE no DDATA is sent: with a queue the changes are stored and published
// later, without one they are dropped. So is an update that finds the channel full.
// With ChangeOnValue enabled, updates that do not differ from the last value
// sent for the tag (beyond its deadband) are suppressed; a dropped update does
// not count as sent, so it is retried on the next scan. A queue only takes
// changes, even with ChangeOnValue disabled.
func (e *EdgeNode) HandleTagUpdate(u TagUpdate) {
	e.plcMu.Lock()
	if e.values[u.PLCName] == nil {
		e.values[u.PLCName] = make(map[string]TagUpdate)
	}
	e.values[u.PLCName][u.Tag] = u
	e.plcMu.Unlock()

	sample := cov.Sample{Key: covKey(u.PLCName, u.Tag), Value: u.Value, Quality: u.Quality, Deadband: u.Deadband}
	filter, offline := e.cov, false
	if e.sm.State() != Online {
		if e.queue == nil {
			return
		}
		filter, offline = e.offlineCov, true
		if e.cov == nil {
			sample.Deadband = cov.Deadband{}
		}
	}
	filter.Offer(sample, func() bool {
		if e.queue == nil && e.sm.State() != Online {
			return false // went offline meanwhile: not sent
		}
		select {
		case e.updates <- update{u, offline}:
			// Recorded after the node went online, it could hide a change of
			// the next outage.
			return !offline || e.sm.State() != Online
		default:
			if offline {
				e.queue.discard(1)
			}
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
		if err := e.connect(ctx); err != nil {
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
	// Before the births: what an earlier connection did not confirm is queued.
	e.requeue()
	e.sentEpoch = e.epoch.Load()
	e.historyFrom = time.Now().Add(e.historyDelay)
	e.discardRemoved(e.devices)
	if err := e.publishBirths(ctx); err != nil {
		e.sm.Transition(EventConnectFail)
		return err
	}
	return nil
}

// connect opens a new MQTT session whose will is the NDEATH of that session.
// The number starts at 0 and goes up by one per session, wrapping after 255.
func (e *EdgeNode) connect(ctx context.Context) error {
	bdSeq := e.nextBdSeq
	will, err := BuildNDEATH(bdSeq)
	if err != nil {
		return fmt.Errorf("sparkplug: NDEATH encode: %w", err)
	}
	e.client.SetWill(nodeTopic(e.groupID, e.nodeID, "NDEATH"), will, 1, false)
	// Before Connect, so that nothing sent on the new connection has the old number.
	e.epoch.Add(1)
	if err := e.client.Connect(ctx); err != nil {
		return err
	}
	e.bdSeq.Store(bdSeq)
	e.nextBdSeq = (bdSeq + 1) % 256
	return nil
}

// publishBirths publishes NBIRTH, then the DBIRTH of every connected PLC, and
// transitions SM to Online. Called on every connection and on NCMD rebirth; the
// caller holds pubMu. bdSeq does not change: the session is the same.
func (e *EdgeNode) publishBirths(ctx context.Context) error {
	clear(e.born) // an NBIRTH starts over: hosts forget the devices
	nbirthData, err := BuildNBIRTH(&e.seq, e.bdSeq.Load())
	if err != nil {
		return fmt.Errorf("sparkplug: NBIRTH encode: %w", err)
	}
	if err := e.publish(ctx, nodeTopic(e.groupID, e.nodeID, "NBIRTH"), 0, nbirthData); err != nil {
		return fmt.Errorf("sparkplug: NBIRTH: %w", err)
	}

	for _, dev := range e.devices {
		if session := e.session(dev.DeviceID); session != 0 {
			e.publishDBIRTH(ctx, dev, session)
		}
	}

	e.sm.Transition(EventConnectSuccess)
	// Re-send every tag as DDATA (#60). Reset after going Online: an update
	// recorded as sent while the node was still offline (and then dropped by
	// publishLoop) is forgotten here.
	e.cov.Reset()
	e.offlineCov.Reset() // the next outage starts from nothing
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
		if m.Name != nil && *m.Name == rebirthMetric {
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
	var ticks <-chan time.Time // nil without a queue
	if e.queue != nil {
		ticker := time.NewTicker(confirmInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		// Live updates and PLC changes go before the queued ones.
		select {
		case <-e.done:
			return
		case <-e.devicesCh:
			e.syncDevices()
		case u := <-e.updates:
			e.publishUpdate(u)
		case <-ticks:
			e.tick()
		default:
			if e.sendBacklog() {
				continue
			}
			select {
			case <-e.done:
				return
			case <-e.devicesCh:
				e.syncDevices()
			case u := <-e.updates:
				e.publishUpdate(u)
			case <-ticks:
				e.tick()
			case <-e.wake:
			}
		}
	}
}

// publishUpdate sends one DDATA. An update whose tag is not in a current DBIRTH
// is dropped, as Sparkplug requires; its value goes in the next DBIRTH. With a
// queue, an update of an outage or one that cannot be published is stored.
func (e *EdgeNode) publishUpdate(u update) {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	if e.queue != nil && (u.offline || e.sm.State() != Online) {
		e.storeUpdates(u)
		return
	}
	tag, ok := e.born[u.PLCName].tags[u.Tag]
	if e.sm.State() != Online || !ok {
		return
	}
	if e.queue != nil {
		e.checkConnection()
	}
	data, err := BuildDDATA(tag, u.TagUpdate, e.seq.Next())
	if err != nil {
		e.log.Warn("sparkplug: DDATA encode error", slog.String("tag", u.Tag), slog.String("err", err.Error()))
		return
	}
	if err := e.publish(context.Background(), deviceTopic(e.groupID, e.nodeID, u.PLCName, "DDATA"), 0, data); err != nil {
		e.log.Warn("sparkplug: DDATA publish error", slog.String("tag", u.Tag), slog.String("err", err.Error()))
		if e.queue != nil {
			e.stalled = true
			e.queueUpdates([]TagUpdate{u.TagUpdate})
		}
		return
	}
	if e.queue != nil {
		if c, err := newChange(u.TagUpdate); err == nil {
			e.track(c)
		}
	}
}

// covKey identifies a tag in the change-on-value filter.
func covKey(plcName, tag string) string { return plcName + "/" + tag }

func nodeTopic(group, node, verb string) string {
	return fmt.Sprintf("spBv1.0/%s/%s/%s", group, verb, node)
}

func deviceTopic(group, node, device, verb string) string {
	return fmt.Sprintf("spBv1.0/%s/%s/%s/%s", group, verb, node, device)
}
