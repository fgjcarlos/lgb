# Change-on-value (COV)

LGB scans every configured tag at the PLC's `scanRate`. Change-on-value lets each
consumer receive a tag update only when its value changed, optionally beyond a
numeric deadband.

## Per-consumer evaluation

Every consumer owns its own COV state: "the last value delivered to me".

| Consumer | Toggle | Default |
|----------|--------|---------|
| Sparkplug DDATA | `changeOnValue.sparkplug` | `true` |
| Realtime UI feed (`/api/ws/tags`), one state per WebSocket client | `changeOnValue.realtime` | `true` |
| Historian samples | `changeOnValue.historian` | `false` (one sample per scan) |

Because the state is per consumer, one consumer never affects another: if a slow
WebSocket client's buffer is full, the update it missed is offered again on the
next scan, while other clients are unaffected. A dropped delivery is never
recorded as delivered.

The historian follows the same drop policy: samples go through a bounded
in-memory buffer (1024 samples) to a background writer. If the store is slow or
stalled (disk stall, long SQLite write, a backup's `VACUUM INTO`) and the buffer
fills up, new samples are dropped instead of blocking PLC scanning or the other
consumers. Drops are counted and logged as `historian buffer full, dropping
samples` (at most once every 10 seconds, with the running `dropped_total`). With
`changeOnValue.historian` on, a dropped sample is offered again on the next scan;
with it off, the samples of the stalled period are lost.

An update is always delivered when:

- it is the first value the consumer sees for that tag;
- its quality changed (`good` ↔ `bad`);
- a `Boolean` or `String` value changed, or the value type changed.

Sparkplug resets its state on every birth, so current values are also re-sent as DDATA after it: for every
tag when the node is born (broker connect or reconnect, `Node Control/Rebirth`), and for the tags of one PLC when only that
PLC is (it connects, reconnects or is edited). A realtime client's
state resets when it (re)subscribes.

OPC UA is not affected: its clients poll or use their own monitored-item deadbands.

## During a broker outage

The Sparkplug [store-and-forward queue](sparkplug-outages.md) takes only changes,
even with `changeOnValue.sparkplug` disabled. When it is enabled, the deadbands
apply to the queued changes too; the heartbeat does not.

## Heartbeat

With COV a tag that stays constant is never re-sent, so a consumer cannot tell
"unchanged" from "stale/lost". Each consumer accepts an optional heartbeat: even
when the value did not change beyond the deadband, the current value is delivered
if nothing was delivered for that tag within the interval.

```yaml
changeOnValue:
  sparkplugHeartbeat: 60s   # re-publish unchanged tags as DDATA at least every 60s
  realtimeHeartbeat: 30s    # per WebSocket client
  historianHeartbeat: 15m   # at least one historian sample per tag every 15m
```

- Disabled by default (empty). When set it must be a positive Go duration
  (`30s`, `5m`, `1h`); `lgb config validate` rejects anything else.
- It only applies to a consumer with change-on-value enabled; without COV that
  consumer already receives every scan.
- It lives in each consumer's own COV state (no global timer): a heartbeat
  delivery resets the interval exactly like a change, a dropped delivery does not
  and is retried on the next scan.
- It is evaluated when a scan offers the tag, so a heartbeat fires on the first
  scan at or after the interval (resolution = the PLC's `scanRate`).
- Like the other settings, it can be set from the environment, e.g.
  `LGB_CHANGEONVALUE_SPARKPLUGHEARTBEAT=60s`.

## Deadband

Numeric tags accept an optional deadband:

```yaml
changeOnValue:
  sparkplug: true
  realtime: true
  historian: false

plcs:
  - name: line1
    address: 10.0.0.5:44818
    tags:
      - name: Motor.Speed
        type: Float
        deadband:
          absolute: 0.5   # engineering units
          percent: 1      # % of the last delivered value
```

A numeric update is delivered when

```
|new - lastDelivered| > max(absolute, percent / 100 × |lastDelivered|)
```

so when both are set the change must exceed both. The comparison is against the
last *delivered* value, so slow drift accumulates until it crosses the deadband.
With no deadband (both 0, the default) any change is delivered.

Validation (`lgb config validate`, the PLC API and the UI):

- `absolute` must be a finite number ≥ 0;
- `percent` must be between 0 and 100;
- a non-zero deadband is only allowed on numeric types
  (`Int8`…`Int64`, `UInt8`…`UInt64`, `Float`, `Double`).

The deadband is stored with the tag in `plcs.db` and edited in the PLC editor or
through the `deadband` object of each tag in `/api/plcs` (see `docs/api/openapi.yaml`).
Changing a tag's deadband restarts that PLC's scan worker, like any tag change.
