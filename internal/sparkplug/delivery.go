// Store and forward (#192). DDATA goes at QoS 0, so a publish into a dead
// connection succeeds: a change stays unconfirmed until a later round trip with
// the broker is answered. Delivery is at least once.

package sparkplug

import (
	"context"
	"log/slog"
	"time"

	pb "github.com/fgjcarlos/lgb/internal/sparkplug/pb"
	"google.golang.org/protobuf/proto"
)

const (
	confirmInterval = time.Second
	pageSize        = 500 // queued changes read at a time
	storeBatch      = 1000
	maxUnconfirmed  = 100000 // published changes held until the broker answers
)

// QueueStats reports the store-and-forward queue; ok is false without one.
func (e *EdgeNode) QueueStats() (size int, discarded uint64, ok bool) {
	if e.queue == nil {
		return 0, 0, false
	}
	size, discarded = e.queue.Stats()
	return size, discarded, true
}

// storeUpdates queues u and, while the node is offline, everything waiting
// behind it, in one transaction. The caller holds pubMu.
func (e *EdgeNode) storeUpdates(u update) {
	offline := e.sm.State() != Online
	if offline {
		e.requeue() // the connection is lost
	}
	batch := []TagUpdate{u.TagUpdate}
drain:
	for offline && len(batch) < storeBatch {
		select {
		case next := <-e.updates:
			batch = append(batch, next.TagUpdate)
		default:
			break drain
		}
	}
	e.queueUpdates(batch)
}

// saveUpdates queues what Stop found in the channel. The caller holds pubMu.
func (e *EdgeNode) saveUpdates() {
	if e.queue == nil {
		return
	}
	offline := e.sm.State() != Online
	if offline {
		e.requeue()
	}
	var left []TagUpdate
	for {
		select {
		case u := <-e.updates:
			if offline || u.offline {
				left = append(left, u.TagUpdate)
			}
		default:
			e.queueUpdates(left)
			return
		}
	}
}

func (e *EdgeNode) queueUpdates(updates []TagUpdate) {
	changes := make([]change, 0, len(updates))
	for _, u := range updates {
		c, err := newChange(u)
		if err != nil {
			e.log.Warn("sparkplug: DDATA encode error", slog.String("tag", u.Tag), slog.String("err", err.Error()))
			continue
		}
		changes = append(changes, c)
	}
	e.enqueue(changes)
}

// enqueue writes changes to the queue. The caller holds pubMu.
func (e *EdgeNode) enqueue(changes []change) {
	if len(changes) == 0 {
		return
	}
	if err := e.queue.add(changes); err != nil {
		e.log.Error("sparkplug: mqtt queue write error, changes lost", slog.Int("changes", len(changes)), slog.String("err", err.Error()))
		return
	}
	e.backlog = true
}

func newChange(u TagUpdate) (change, error) {
	c := change{plc: u.PLCName, tag: u.Tag, ts: u.Timestamp.UnixNano()}
	if u.Value == nil || u.Quality == "bad" {
		return c, nil
	}
	m, err := EncodeMetric(u.Tag, u.Value, u.Timestamp)
	if err == nil {
		c.metric, err = proto.Marshal(m)
	}
	return c, err
}

// track remembers published changes until they are confirmed. The caller holds
// pubMu.
func (e *EdgeNode) track(changes ...change) {
	for _, c := range changes {
		e.unconfirmed = append(e.unconfirmed, c)
		if c.id != 0 {
			e.lastRow = e.removed + uint64(len(e.unconfirmed))
		}
	}
	// shortcut: a broker that answers nothing for this many changes makes the
	// oldest be forgotten; store them on disk if that happens in practice.
	if over := len(e.unconfirmed) - e.maxUnconfirmed; over > 0 {
		live := over - len(rowIDs(e.unconfirmed[:over])) // the others are in their rows
		if live > 0 {
			e.queue.discard(live)
			if now := time.Now(); now.Sub(e.lastForgotten) >= fullLogInterval {
				e.lastForgotten = now
				e.log.Warn("sparkplug: the broker does not answer, forgetting the oldest unconfirmed changes", slog.Int("limit", e.maxUnconfirmed))
			}
		}
		e.unconfirmed = e.unconfirmed[over:]
		e.removed += uint64(over)
	}
}

// checkConnection requeues what was published on an earlier connection. Call it
// before publishing, so that track never mixes connections. The caller holds
// pubMu.
func (e *EdgeNode) checkConnection() {
	if n := e.epoch.Load(); n != e.sentEpoch {
		e.requeue()
		e.sentEpoch = n
	}
}

// requeue stores the unconfirmed live changes; the queued ones are still in
// their rows. The caller holds pubMu.
func (e *EdgeNode) requeue() {
	var live []change
	for _, c := range e.unconfirmed {
		if c.id == 0 {
			live = append(live, c)
		}
	}
	// Positions are never reused: a confirmation in flight cannot cover what is
	// tracked from now on.
	e.removed += uint64(len(e.unconfirmed))
	e.unconfirmed, e.page = nil, nil
	e.enqueue(live)
}

// confirmAll settles the queue after a clean disconnect: an acknowledged NDEATH
// proves the broker has everything published before it. The caller holds pubMu.
func (e *EdgeNode) confirmAll() {
	ids := append(rowIDs(e.unconfirmed), e.undeleted...)
	e.removed += uint64(len(e.unconfirmed))
	e.unconfirmed, e.page = nil, nil
	if err := e.queue.remove(ids); err != nil {
		e.queueError(err)
	}
}

func rowIDs(changes []change) []int64 {
	var ids []int64
	for _, c := range changes {
		if c.id != 0 {
			ids = append(ids, c.id)
		}
	}
	return ids
}

// queueError pauses the queue until the next tick, so a broken disk is not
// retried in a busy loop. The caller holds pubMu.
func (e *EdgeNode) queueError(err error) {
	e.log.Error("sparkplug: mqtt queue error, retrying", slog.String("err", err.Error()))
	e.stalled, e.page = true, nil
}

func (e *EdgeNode) discardRemoved(devices []DeviceConfig) {
	if e.queue == nil {
		return
	}
	keep := make(map[string]bool, len(devices))
	for _, d := range devices {
		keep[d.DeviceID] = true
	}
	if err := e.queue.discardOtherPLCs(keep); err != nil {
		e.log.Error("sparkplug: mqtt queue error", slog.String("err", err.Error()))
	}
}

// loadPage reads the oldest changes of one born device. The caller holds pubMu.
func (e *EdgeNode) loadPage() bool {
	// Rows stay until confirmed: reading now would send them twice.
	if e.settling || len(e.undeleted) > 0 || e.lastRow > e.removed {
		return false
	}
	for _, dev := range e.devices {
		born, ok := e.born[dev.DeviceID]
		if !ok || born.session != e.session(dev.DeviceID) {
			continue
		}
		page, err := e.queue.page(dev.DeviceID, pageSize)
		if err != nil {
			e.queueError(err)
			return false
		}
		if len(page) > 0 {
			e.page, e.pageDevice = page, dev.DeviceID
			return true
		}
	}
	e.backlog = false
	return false
}

// sendBacklog publishes one historical DDATA, with each tag at most once, and
// reports whether it made progress.
func (e *EdgeNode) sendBacklog() bool {
	if e.queue == nil {
		return false
	}
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	if !e.backlog || e.stalled || e.sm.State() != Online || time.Now().Before(e.historyFrom) {
		return false // a tick asks again
	}
	e.checkConnection()
	if len(e.page) == 0 && !e.loadPage() {
		return false
	}
	device := e.pageDevice
	born, ok := e.born[device]
	if !ok || born.session != e.session(device) {
		e.page = nil // its rows wait for the next DBIRTH
		return true
	}

	var metrics []*pb.Payload_Metric
	var sent []change
	var gone []int64
	seen := make(map[string]bool)
	n := 0
	for ; n < len(e.page) && !seen[e.page[n].tag]; n++ {
		c := e.page[n]
		tag, ok := born.tags[c.tag]
		if !ok {
			gone = append(gone, c.id)
			continue
		}
		m, err := historicalMetric(tag, c)
		if err != nil {
			e.log.Warn("sparkplug: queued change not readable", slog.String("tag", c.tag), slog.String("err", err.Error()))
			gone = append(gone, c.id)
			continue
		}
		seen[c.tag] = true
		metrics, sent = append(metrics, m), append(sent, c)
	}
	if len(gone) > 0 {
		if err := e.queue.remove(gone); err != nil {
			e.queueError(err)
			return false
		}
		e.queue.discard(len(gone))
		e.log.Warn("sparkplug: discarded queued changes of tags no longer configured",
			slog.String("device", device), slog.Int("changes", len(gone)))
	}
	if len(metrics) > 0 {
		seq := e.seq.Next()
		data, err := proto.Marshal(&pb.Payload{Timestamp: uint64Ptr(uint64(time.Now().UnixMilli())), Seq: &seq, Metrics: metrics})
		if err == nil {
			err = e.publish(context.Background(), deviceTopic(e.groupID, e.nodeID, device, "DDATA"), 0, data)
		}
		if err != nil {
			e.log.Warn("sparkplug: historical DDATA publish error", slog.String("device", device), slog.String("err", err.Error()))
			e.stalled, e.page = true, nil
			return false
		}
		e.track(sent...)
	}
	if e.page = e.page[n:]; len(e.page) == 0 {
		e.startConfirm()
	}
	return true
}

func historicalMetric(tag TagDef, c change) (*pb.Payload_Metric, error) {
	m := &pb.Payload_Metric{}
	var err error
	if c.metric == nil {
		m, err = tagMetric(tag, TagUpdate{Quality: "bad", Timestamp: time.Unix(0, c.ts)})
	} else {
		err = proto.Unmarshal(c.metric, m)
	}
	if err != nil {
		return nil, err
	}
	historical := true
	m.IsHistorical = &historical
	return m, nil
}

// startConfirm asks the broker for a round trip that covers what was published
// so far, one at a time. The caller holds pubMu.
func (e *EdgeNode) startConfirm() {
	if len(e.unconfirmed)+len(e.undeleted) == 0 || e.sm.State() != Online {
		return
	}
	if e.confirming {
		e.confirmAgain = true
		return
	}
	e.confirming, e.confirmAgain = true, false
	upTo, epoch := e.removed+uint64(len(e.unconfirmed)), e.sentEpoch
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.confirm(upTo, epoch)
	}()
}

// confirm settles the changes up to position upTo once the broker answers an
// UNSUBSCRIBE of a topic never subscribed.
func (e *EdgeNode) confirm(upTo, epoch uint64) {
	ctx, cancel := context.WithTimeout(e.ctx, publishTimeout)
	err := e.client.Unsubscribe(ctx, nodeTopic(e.groupID, e.nodeID, "NCMD")+"/lgb-confirm")
	cancel()
	if err != nil {
		e.log.Debug("sparkplug: publishes not confirmed yet", slog.String("err", err.Error()))
	}

	e.pubMu.Lock()
	var ids []int64
	// A round trip only confirms publishes made on its own connection.
	confirmed := err == nil && epoch == e.epoch.Load() && e.sm.State() == Online
	if confirmed && upTo > e.removed {
		n := int(upTo - e.removed)
		ids = rowIDs(e.unconfirmed[:n])
		e.unconfirmed, e.removed = e.unconfirmed[n:], upTo
	}
	ids = append(ids, e.undeleted...)
	e.settling = len(ids) > 0
	e.pubMu.Unlock()

	// Outside pubMu: a slow disk must not delay live values.
	removeErr := e.queue.remove(ids)

	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	e.confirming, e.settling, e.undeleted = false, false, nil
	switch {
	case removeErr != nil:
		e.undeleted = ids
		e.queueError(removeErr)
	case confirmed && e.confirmAgain:
		e.startConfirm()
	}
	e.signalWake()
}

// tick retries what failed and confirms what is pending.
func (e *EdgeNode) tick() {
	e.pubMu.Lock()
	defer e.pubMu.Unlock()
	e.stalled = false
	if e.sm.State() != Online {
		e.requeue() // a crash during the outage must not lose what is in memory
		return
	}
	e.startConfirm()
}

// signalWake tells the publisher that there may be queued changes to send.
func (e *EdgeNode) signalWake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}
