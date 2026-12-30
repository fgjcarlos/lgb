# Logix Gateway Bridge (LGB)

[![CI](https://github.com/fgjcarlos/lgb/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/fgjcarlos/lgb/actions/workflows/ci.yml)

**LGB is an open source bidirectional gateway between Rockwell ControlLogix / CompactLogix PLCs and modern IIoT standards (OPC UA, MQTT Sparkplug B).**

It exposes PLC tags as OPC UA variables and Sparkplug B metrics, accepts writes from both protocols with explicit ACLs, and provides a modern web UI for tag mapping, diagnostics, backups, and user management.

> The goal is simple: **bridge the proprietary Allen-Bradley CIP world to open IIoT standards, with a usable interface and full operational features — no expensive commercial gateway required.**

---

## Why LGB?

Connecting Rockwell PLCs to modern IIoT systems usually requires expensive commercial gateways (Kepware, Cogent DataHub, Ignition) or fragile Node-RED stacks. LGB focuses on the missing middle:

- Native EtherNet/IP (CIP) communication with ControlLogix and CompactLogix
- Bidirectional OPC UA server with namespace per PLC
- Bidirectional MQTT Sparkplug B Edge Node (one Edge Node, multiple Devices)
- Visual tag mapping with explicit write ACL per tag
- Audit trail for all PLC writes and admin actions
- Local historian with per-tag, per-PLC and global retention ([docs](docs/historian-retention.md))
- Per-consumer change-on-value with optional per-tag deadband ([docs](docs/change-on-value.md))
- Store and forward of Sparkplug data during a broker outage ([docs](docs/sparkplug-outages.md))
- Built-in backup system with rotation, schedules, and remote repositories (restic) and restore from the UI ([runbook](docs/backup-restore.md))
- Multi-platform: Docker first, native binaries for Linux / Windows / macOS / ARM (Raspberry Pi)

LGB does not implement control logic. The PLC stays in charge of control — LGB is a translator and observability layer.

---

## Project status

**Status: early releases.** The scope below is implemented and published in [GitHub Releases](https://github.com/fgjcarlos/lgb/releases), but it has had little use with real PLCs. Read [SECURITY.md](./SECURITY.md) before using it in production.

See [ROADMAP.md](./ROADMAP.md) for the phases and [docs/adr](./docs/adr/) for the architecture decisions.

---

## Core principles

- **The PLC stays in charge of control.** LGB is a gateway, not a controller.
- **Bidirectional by design.** Writes from OPC UA and Sparkplug DCMD propagate to the PLC, gated by explicit per-tag ACLs.
- **Open IIoT standards on the gateway side.** OPC UA and MQTT Sparkplug B as published specs, no vendor lock-in on the consumer side.
- **Edge-first.** Pure-Go binary, no CGo, runs on Raspberry Pi as well as on a server.
- **Multi-platform from day one.** Docker first, native binaries for Linux / Windows / macOS / ARM with the same code.
- **Security as a product requirement.** Bcrypt password hashing, JWT sessions, per-tag write ACLs, a rotated and searchable [audit trail](docs/deployment.md#audit-trail), TLS.
- **Industrial-friendly operations.** Clear diagnostics, hot-reload of PLC connections without restart, integrity-checked backups.

---

## Target users

- Industrial IoT engineers
- Automation and OT/IT integrators
- SCADA / MES developers who need Rockwell access through open protocols
- Edge computing deployments
- Smart manufacturing and Industry 4.0 projects

---

## Scope

LGB stays intentionally focused:

- Up to ~10 ControlLogix / CompactLogix PLCs in a single gateway instance
- EtherNet/IP (CIP) driver via `gologix`, with Multi-Service Packet batching
- OPC UA server (bidirectional) via `gopcua/opcua`, anonymous or with the gateway's users
- MQTT Sparkplug B Edge Node (bidirectional) via `eclipse/paho.mqtt.golang` and a project-owned Sparkplug protocol layer
- Visual PLC connection management with hot-reload (add / remove a PLC without restart)
- Tag mapping editor with explicit writable ACL per tag
- Write rules left over from removed PLCs or tags are flagged, deletable together, and reported by `lgb doctor`
- Audit trail for writes and administrative actions
- Local historian on SQLite (`modernc.org/sqlite`, pure Go)
- Backup module with `restic`: multi-repo, retention policies, schedules, restore from UI
- First admin user from environment variables, JWT auth with revocable sessions, role-based access (admin / operator / viewer) and user management from the web UI or `lgb users`
- REST API and WebSocket channel for the web UI
- Docker Compose deployment + native binary builds

Non-goals for now:

- Control logic execution (stays in the PLC)
- Legacy PLC families (MicroLogix, SLC500, PLC-5) — modern only for now
- High availability / clustering
- Multi-tenancy
- SSO / LDAP
- Built-in analytics dashboards (the recommended path is consuming Sparkplug or OPC UA from Grafana, Ignition, or similar)

---

## Architecture

```text
            ┌──────────────────────────────────────────┐
            │                Web UI                     │
            │             React + Vite                  │
            └──────────────────┬───────────────────────┘
                               │
                         REST / WebSocket
                               │
            ┌──────────────────▼───────────────────────┐
            │                LGB Core                   │
            │                  Go                       │
            │                                           │
            │   PLC Manager   ↔   Tag Store   ↔   APIs  │
            │   (goroutine                              │
            │    per PLC)                               │
            └─┬──────────┬──────────────┬────────┬────┬─┘
              │          │              │        │    │
              ▼          ▼              ▼        ▼    ▼
       ┌──────────┐  ┌────────┐  ┌──────────┐  ┌───┐ ┌──────────┐
       │ Rockwell │  │  OPC   │  │ Sparkplug│  │   │ │ Restic   │
       │   PLCs   │  │  UA    │  │   B      │  │SQL│ │ backups  │
       │ (CIP via │  │ Server │  │ (paho +  │  │ite│ │ (multi-  │
       │ gologix) │  │        │  │  custom) │  │   │ │  repo)   │
       └──────────┘  └────────┘  └──────────┘  └───┘ └──────────┘
```

---

## Install or build LGB

Download the archive for your platform and `checksums.txt` from [GitHub Releases](https://github.com/fgjcarlos/lgb/releases), or pull the matching `ghcr.io/fgjcarlos/lgb:<version-tag>` image for Linux amd64 or arm64.

To build from source, use Make, Go (see [`go.mod`](go.mod)) and Node.js/npm (see [`frontend/.nvmrc`](frontend/.nvmrc)):

```sh
make build-with-ui
```

This writes `bin/lgb` with the web UI embedded. `bin/` is not tracked by Git.

## Getting started (development stack)

The development stack runs the gateway binary, the PLC simulator, and an MQTT broker locally using Docker Compose.

### Prerequisites

- Docker Engine 24+ with the Compose plugin
- Node.js/npm (see [`frontend/.nvmrc`](frontend/.nvmrc)) to build the web UI
- `LGB_AUTH_JWTSECRET` (or the legacy spelling `LGB_AUTH_JWT_SECRET`) set in
  your shell or in a local `.env` file
- `LGB_MQTT_PASSWORD` set the same way (the dev broker requires
  authentication; see [MQTT broker security](#mqtt-broker-security))

### Quick start

```sh
# 1. Copy the example env file and supply a value for LGB_AUTH_JWTSECRET.
#    (The legacy spelling LGB_AUTH_JWT_SECRET is also accepted by the
#    loader — see internal/config/loader.go and #65.)
#    Do NOT use any placeholder value as a production key.
#    Do NOT commit the filled-in file.
cp docker/.env.dev.example docker/.env.dev
# edit docker/.env.dev and set a real (non-placeholder) value

# 2. Build the SPA so gateway go:embed has an index.html to serve at /.
#    Without this step / returns 404. Required once per clone; re-run after
#    pulling frontend changes.
(cd frontend && npm ci && npm run build)

# 3. Start the stack (gateway + plcsim + mqtt).
make docker-up

# 4. Verify the gateway is healthy.
curl http://localhost:8080/health

# 5. Stop the stack and remove volumes (resets users.db, so the first admin
#    user is created again).
make docker-down
```

### Frontend checks

CI runs the same commands on every pull request:

```sh
cd frontend
npm run lint   # ESLint (--max-warnings 0) + tsc type check
npm test       # Vitest + React Testing Library
```

### Authentication requirement

The dev stack **requires** `LGB_AUTH_JWTSECRET` (or its legacy spelling
`LGB_AUTH_JWT_SECRET`) to be set before starting. The gateway refuses to
start without it. Export the variable in your shell or fill in
`docker/.env.dev` (copied from `docker/.env.dev.example`). The example file
ships with the variable name only — you must generate the value yourself
and never commit a real one. `make docker-up` / `make docker-down` pass
`docker/.env.dev` to compose when it exists; plain `docker compose` does not
read it, so add `--env-file docker/.env.dev` if you call compose directly.

The dev compose also wires `LGB_AUTH_ADMIN_USER` and `LGB_AUTH_ADMIN_PASSWORD`
into the gateway container with dev-only defaults. These seed the first
admin user on the first run (only when `users.db` is empty); see
`docker-compose.dev.yml`. To reset the admin on a dev machine:

```sh
make docker-down
make docker-up
```

Generate a suitable value with:

```sh
openssl rand -hex 32
```

### OPC UA access

The OPC UA server accepts **anonymous clients by default**. Set
`opcua.allowAnonymous: false` with `securityMode: SignAndEncrypt` to require the
username and password of a gateway user. See
[OPC UA access](docs/deployment.md#opc-ua-access) for what each role can do,
client setup, and what changes when upgrading a `Sign` or `SignAndEncrypt`
installation.

### Checking the configuration

`lgb config validate --config lgb.yaml` reports invalid values, and warns about
settings LGB does not know, such as a misspelled name. `lgb server` makes the
same checks: it does not start with an invalid value, and logs the unknown
settings. Changes to the file need a restart; PLCs are
managed from the web UI and the API after the first start.

### Monitoring

`lgb status --config lgb.yaml` asks the gateway on the same machine for its
health. It prints `{"status":"ok",...}`, or `"down"` with exit code 1.

`/health` answers 200 while the process runs. `/readyz` also checks the
databases: it answers 503 with the ones that fail, such as
`{"status":"unavailable","failed":["users"]}`. A PLC or broker outage does not
make the gateway unready, because it recovers without a restart; watch those in
`/metrics`. A database busy with a backup counts as ready.

`/metrics` serves Prometheus metrics: PLC connections, scans, reads, writes and
errors, the MQTT connection and its outage queue. It stays closed until you set
`LGB_SERVER_METRICSTOKEN` (at least 16 characters); the scraper sends the same
value:

```yaml
scrape_configs:
  - job_name: lgb
    scheme: https
    authorization:
      credentials_file: /etc/prometheus/lgb-token
    static_configs:
      - targets: ["lgb.example:8443"]
```

[`examples/prometheus`](examples/prometheus) has example alerts.

### MQTT broker security

The dev Mosquitto broker rejects anonymous clients and does not publish port
1883 to the host; only services on the compose network can reach it. Its
password file is generated at start from `LGB_MQTT_USERNAME` (default `lgb`)
and `LGB_MQTT_PASSWORD` (required), and the gateway receives the same values.

For a real broker, configure the `mqtt` section:

```yaml
mqtt:
  brokerURL: "mqtts://broker.example:8883"   # tcp:// or mqtt:// are plaintext
  username: "lgb"
  passwordFile: "/run/secrets/mqtt"          # or LGB_MQTT_PASSWORD; not both
  tlsCACert: "/etc/lgb/mqtt-ca.pem"          # optional; default is system roots
  tlsCertFile: "/etc/lgb/mqtt-client.pem"    # optional client certificate,
  tlsKeyFile: "/etc/lgb/mqtt-client.key"     #   set both or neither
  tlsInsecureSkipVerify: false               # testing only
  queueMaxChanges: 1000000                   # changes kept while the broker is down; 0 = none
```

TLS settings require a TLS scheme (`mqtts://`, `ssl://`, `tls://`, `tcps://`,
`mqtt+ssl://`, `wss://`); on a plaintext URL `lgb config validate` rejects them
and the gateway refuses to connect. Credentials on a plaintext URL are accepted
but logged as a warning, because they and all Sparkplug traffic, including DCMD
write commands, travel in cleartext. `tlsInsecureSkipVerify: true` is also
logged as a warning.

---

## License

Apache License 2.0. See [LICENSE](./LICENSE) and [NOTICE](./NOTICE).

LGB is not affiliated with, endorsed by, or sponsored by Rockwell Automation, ODVA, the OPC Foundation, the Eclipse Foundation, or OASIS. See [NOTICE](./NOTICE) for trademark acknowledgements.
