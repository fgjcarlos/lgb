# Grafana with LGB Sparkplug B

LGB publishes Sparkplug B protobuf, not JSON. The tiny Go bridge in this directory is an LGB-specific decoder for **named numeric DDATA metrics** using the repository's Sparkplug protobuf types. It is not a generic Sparkplug alias decoder: it deliberately ignores aliases, string/boolean metrics, and all non-DDATA messages. Use Ignition MQTT Engine (see [`../ignition/README.md`](../ignition/README.md)) for a general Sparkplug decoder.

## Run the read-only bridge

Use Go from the repository root so the bridge can import LGB's internal protobuf package. Give it a dedicated MQTT identity with subscribe-only ACL for the bridge's filters: `spBv1.0/+/DDATA/+/+`, `spBv1.0/+/DBIRTH/+/+`, `spBv1.0/+/DDEATH/+/+`, `spBv1.0/+/NBIRTH/+`, and `spBv1.0/+/NDEATH/+`; grant no publish/NCMD/DCMD permission. Supply a trusted broker CA and TLS broker URL, for example:

```sh
MQTT_BROKER=ssl://broker.example.net:8883 MQTT_CA=/etc/lgb/broker-ca.pem \
MQTT_USER=lgb-metrics MQTT_PASSWORD='...' go run ./examples/grafana
```

The HTTP scrape listener binds only to `127.0.0.1:9108` and serves `/metrics` as Prometheus text exposition (`text/plain; version=0.0.4; charset=utf-8`). Output is sorted and stable: label values are escaped per the exposition format and each Sparkplug metric name is sanitised into a valid `lgb_sparkplug_<name>` gauge with `group`, `node`, `device`, and `metric` labels. The process keeps the latest numeric value for each group, edge node, device, and metric, capped at 10000 series so a churning device set cannot grow memory without limit; new series rejected by the cap are logged at a bounded cadence so the overflow is visible, and unprocessable topics or payloads are counted and logged the same way so a buggy publisher cannot flood the log. Values are held as `float64`, so integers above 2^53 are only approximate; UInt64 is decoded unsigned and never exported as a negative number, while an integer that does not fit its declared 8- or 16-bit datatype is skipped as malformed instead of being silently wrapped. Subscriptions are replayed from Paho's `OnConnect` handler, so the bridge resumes receiving DDATA and lifecycle messages after a broker restart without a process restart, and a failed or unacknowledged subscribe is logged and retried on the next connect. Every (re)connect first discards all retained series, because a death published while the bridge was disconnected is lost (Paho's default session is not persistent and LGB publishes `NDEATH`/`DDEATH` non-retained); LGB republishes every tag as `DDATA` after each birth, so live devices refill the map and a node that died while the bridge was away cannot keep exporting frozen values. Sparkplug B uses two topic shapes: device-level messages (`DDATA`, `DBIRTH`, `DDEATH`) are five-part `spBv1.0/<group>/<message type>/<node>/<device>`, while node-level messages (`NBIRTH`, `NDEATH`) are four-part `spBv1.0/<group>/<message type>/<node>`. `DDEATH` drops that device's series, `NDEATH` drops every series of that edge node, and `DBIRTH`/`NBIRTH` are acknowledged as liveness only. The broker URL must be `ssl://hostname[:port]` with no userinfo, and certificates are verified against `MQTT_CA` and the broker hostname; never disable verification in production.

## Prometheus and Grafana

A local Prometheus can scrape the bridge:

```yaml
scrape_configs:
  - job_name: lgb-sparkplug
    scrape_interval: 15s
    static_configs:
      - targets: ["127.0.0.1:9108"]
```

Add a Prometheus datasource in Grafana pointing to Prometheus (commonly `http://localhost:9090` for a local setup, or the secured service URL in a deployment). Query the gauge by its sanitised metric name, e.g. `lgb_sparkplug_Temperature`; narrow by `group`, `node`, `device`, or `metric` when needed, and proxy the bridge endpoint securely if Prometheus is remote.
