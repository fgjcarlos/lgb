# Sparkplug data during a broker outage

While the MQTT broker cannot be reached, LGB keeps the tag changes on disk. When
the connection is back, it publishes the births and then those changes, marked as
historical and with their original timestamps. Live values keep going out while
the queue empties.

## What is stored

- Changes only, even with [change-on-value](change-on-value.md) disabled. The
  first value of each tag read during an outage is stored, then every value that
  differs from the previous one. A change of quality counts as a change.
- With `changeOnValue.sparkplug` enabled, the deadband of each tag applies. The
  heartbeat does not.
- A bad value is stored and sent as a null metric.
- Values published just before the connection was found to be lost (see
  [Duplicates](#duplicates)).

The queue is the file `outbox.db` in the data directory. It survives a restart,
and a clean stop during an outage saves what is still in memory.

## Limit

```yaml
mqtt:
  queueMaxChanges: 1000000   # default; 0 turns the queue off
```

or `LGB_MQTT_QUEUEMAXCHANGES`. When the queue is full, the oldest changes are
discarded, with a warning in the log. Without a queue (`0`), the changes of an
outage are dropped and only the current values are sent after the reconnection.
Changes already in the file stay there and are sent if the queue is turned on
again; to avoid it, delete `outbox.db` with the gateway stopped.

A queued change takes about **107 bytes** on disk (measured with 100000 changes
of `Float` tags with 19-character names; longer names take more), so the default
limit is about 110 MB. SQLite reuses the space of sent changes but does not
shrink the file. To reclaim it, stop the gateway with an empty queue
(`lgb_mqtt_queue_size 0`) and delete `outbox.db`.

How long the default lasts depends on how often values change: 100 tags that
change every second fill it in under 3 hours. In the same measurement, on a
virtual server with 6 CPUs, storing 100000 changes and reading them back to send
them took about 1 second each, without counting the network.

## How hosts receive it

After the NBIRTH and DBIRTHs, the queued changes arrive as DDATA whose metrics
have `is_historical` set and the timestamp of the scan that read them. A
Sparkplug host records them as history and does not take them as current values.
LGB has not been tested with Ignition yet
([#193](https://github.com/fgjcarlos/lgb/issues/193)).

- They are sent from 30 seconds after the connection. Live values do not wait.
  After a broker restart this gives the hosts time to reconnect: the broker keeps
  nothing for a client that is not connected, and LGB cannot know whether a host
  is listening. **A host that comes back later misses the history**; the values
  are still in the local historian when it is enabled.
- One message carries one device and each tag at most once.
- The queued changes of a device are sent from oldest to newest. Live messages
  go between them.
- Changes of a PLC that is not connected wait for its DBIRTH.
- Changes of a PLC or tag that is no longer configured are discarded. Renaming a
  PLC or a tag counts as removing it.
- Changes queued before the type of a tag was edited keep the old type.

## Duplicates

Delivery is **at least once**: a host can receive the same value twice, with the
same timestamp.

Sparkplug sends data at QoS 0, so a publish into a dead connection looks like a
success. LGB therefore keeps each value until the broker answers a later request
(an UNSUBSCRIBE of `spBv1.0/<groupID>/NCMD/<edgeNodeID>/lgb-confirm`, a topic it
never subscribes to), about once a second. If the connection is lost first, the
value is queued and sent again as historical.

Values waiting for that answer are held in memory, at most 100000. They
go to the disk within a second of the loss being detected. A crash or a power cut
loses what is only in memory, and a power cut can lose the last writes to the
queue.

## Metrics

| Metric | Meaning |
|--------|---------|
| `lgb_mqtt_queue_size` | Changes waiting in the queue. |
| `lgb_mqtt_queue_discarded_total` | Changes discarded since the start: queue full, PLC or tag removed, or not stored (disk error, more updates than the queue could take in, or more than 100000 values without an answer of the broker, some of which may have arrived). |

Both are absent when the queue is off.

## Backups

`outbox.db` is not part of the [backup](backup-restore.md): it holds data in
transit, not the state of the gateway. The queued values are still in the local
historian when it is enabled.
