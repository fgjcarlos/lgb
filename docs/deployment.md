# Deployment Guide

This guide deploys the current checkout using the production Dockerfile, persistent state, HTTPS, and authenticated MQTT over TLS. Compose binds HTTPS to loopback and does not publish the broker. It explicitly mounts `docker/production/lgb.yaml`, matching the image command, and builds source rather than using a stale published image.

## Prerequisites and secrets

Install Docker Engine with Compose plugin, OpenSSL, and Mosquitto utilities (`mosquitto_passwd`). Keep credentials and certificate material outside the checkout. The examples below use documentation-only names and generated ephemeral material: replace `lgb.example.test` with a DNS name you control; never copy a real private key into the repository.

```bash
umask 077
export LGB_HOME="$HOME/.config/lgb"
mkdir -p "$LGB_HOME/https" "$LGB_HOME/mqtt-tls" "$LGB_HOME/mqtt-secret"
chmod 700 "$LGB_HOME" "$LGB_HOME/https" "$LGB_HOME/mqtt-tls" "$LGB_HOME/mqtt-secret"
sudo install -d -m 0700 -o 65532 -g 65532 "$LGB_HOME/data"
openssl rand -hex 32
openssl rand -hex 24
```

Create `$LGB_HOME/.env` (mode `0600`) with unique generated values; never reuse secrets:

```dotenv
LGB_AUTH_JWTSECRET=<generated-32-byte-secret>
LGB_AUTH_ADMIN_USER=admin
LGB_AUTH_ADMIN_PASSWORD=<generated-password-at-least-12-characters>
LGB_TLS_DIR=/absolute/path/to/.config/lgb/https
LGB_MQTT_TLS_DIR=/absolute/path/to/.config/lgb/mqtt-tls
LGB_MQTT_SECRET_DIR=/absolute/path/to/.config/lgb/mqtt-secret
LGB_DATA_DIR=/absolute/path/to/.config/lgb/data
```

Keep `LGB_AUTH_ADMIN_PASSWORD` in `$LGB_HOME/.env` for the first start; Compose forwards that interpolated value to LGB. Keep `.env` outside the checkout with mode `0600`. After bootstrap, remove the password entry from `.env`. To ensure the recreated container truly has no password variable (rather than an empty one), use the opt-in `docker/production/no-bootstrap.yml` override for that recreation and all later updates. It uses Compose's `!reset` tag and requires Docker Compose 2.24.0 or newer.

The MQTT identity is intentionally fixed as `lgb`, matching `docker/production/acl`; it is not configurable through an environment variable. Generate a distinct MQTT password and save it in a password manager. Compose consumes it from `mqtt-secret/lgb-password` while Mosquitto consumes its hashed equivalent from `mqtt-secret/passwd`:

```bash
umask 077
printf '%s\n' '<generated-mqtt-password>' > "$LGB_HOME/mqtt-secret/lgb-password"
mosquitto_passwd -c "$LGB_HOME/mqtt-secret/passwd" lgb
chmod 640 "$LGB_HOME/mqtt-secret/lgb-password" "$LGB_HOME/mqtt-secret/passwd"
```

Enter the same generated MQTT password when prompted by `mosquitto_passwd`. Protect `.env` with `chmod 600 "$LGB_HOME/.env"`; do not print it in troubleshooting output or put it in the repository.

## TLS certificates and permissions

Create a private local CA and server certificates with SANs matching the endpoints clients actually use. The following recipe produces a CA and one certificate usable for local HTTPS and the broker: add all actual DNS/IP SANs as needed. For public or production deployments, use your organization-approved CA and renew/rotate according to its policy.

```bash
mkdir -p "$LGB_HOME/pki"
cd "$LGB_HOME/pki"
openssl req -x509 -newkey rsa:3072 -nodes -days 3650 -keyout ca.key -out ca.crt \
  -subj '/CN=LGB local documentation CA'
openssl req -newkey rsa:3072 -nodes -keyout broker.key -out broker.csr \
  -subj '/CN=lgb.example.test'
printf 'subjectAltName=DNS:lgb.example.test,DNS:localhost,DNS:mosquitto,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' > server.ext
openssl x509 -req -in broker.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out broker.crt -days 365 -sha256 -extfile server.ext
install -m 0644 broker.crt "$LGB_HOME/https/server.crt"
install -m 0640 broker.key "$LGB_HOME/https/server.key"
install -m 0644 ca.crt "$LGB_HOME/https/ca.crt"
install -m 0644 ca.crt "$LGB_HOME/mqtt-tls/ca.crt"
install -m 0644 broker.crt "$LGB_HOME/mqtt-tls/broker.crt"
install -m 0640 broker.key "$LGB_HOME/mqtt-tls/broker.key"
cd -
```

The certificate must have `subjectAltName` for every HTTPS hostname/IP clients use, and `DNS:mosquitto` because LGB verifies the broker at that Compose hostname. Before starting Compose, require the broker DNS SAN explicitly, then verify its chain and hostname:

```bash
openssl x509 -in "$LGB_HOME/mqtt-tls/broker.crt" -noout -ext subjectAltName | grep -Eq 'DNS:mosquitto([,[:space:]]|$)' &&
openssl verify -verify_hostname mosquitto -CAfile "$LGB_HOME/mqtt-tls/ca.crt" -purpose sslserver "$LGB_HOME/mqtt-tls/broker.crt" &&
openssl verify -verify_hostname localhost -CAfile "$LGB_HOME/https/ca.crt" -purpose sslserver "$LGB_HOME/https/server.crt"
```

The first command fails closed if the certificate has no SAN or lacks `DNS:mosquitto`, including a CN-only certificate. Do not rely on `openssl verify -verify_hostname` alone for this check: OpenSSL may accept a matching common name when the SAN is absent. Successful chain checks print `OK`. Issue a certificate with the required DNS/IP SAN instead of disabling verification. For production, issue separate HTTPS and broker certificates with only their required SANs. The compose references above need `server.crt`/`server.key` in the HTTPS directory and `ca.crt`/`broker.crt`/`broker.key` in the MQTT TLS directory. The example CA key and signing files stay outside both mounted runtime directories; remove them securely according to your host policy after issuance.

The LGB container runs as UID/GID `65532`; Mosquitto runs as `1883:1883`. The named `mosquitto-data` volume is mounted at `/mosquitto/data` and the broker runs as `1883:1883`, so the volume directory must be writable by that UID/GID; Docker initializes a new named volume from the image directory ownership, while existing volumes retain their ownership. If an existing volume is not writable, correct only that volume's ownership during a maintenance window, without pruning unrelated Docker data. Read-only file mounts avoid exposing unrelated private files from shared certificate/secret directories. Ensure the LGB process can read the HTTPS key and MQTT password, and Mosquitto can read the broker key and hashed password. A portable group-based setup is:

```bash
sudo chown 65532:65532 "$LGB_HOME/https/server.key" "$LGB_HOME/mqtt-secret/lgb-password"
sudo chmod 640 "$LGB_HOME/https/server.key" "$LGB_HOME/mqtt-secret/lgb-password"
sudo chown 1883:1883 "$LGB_HOME/mqtt-tls/broker.key" "$LGB_HOME/mqtt-secret/passwd"
sudo chmod 640 "$LGB_HOME/mqtt-tls/broker.key" "$LGB_HOME/mqtt-secret/passwd"
sudo chmod 644 "$LGB_HOME/https/server.crt" "$LGB_HOME/mqtt-tls/ca.crt" "$LGB_HOME/mqtt-tls/broker.crt"
namei -l "$LGB_HOME/https/server.key" "$LGB_HOME/mqtt-tls/broker.key" "$LGB_HOME/mqtt-secret/lgb-password" "$LGB_HOME/mqtt-secret/passwd"
```

Adjust group ownership/ACLs for your host rather than making private keys or passwords world-readable. The Docker daemon must be able to resolve the source paths. These UID/GID steps assume a rootful Linux daemon without user-namespace remapping; use the daemon's mapped IDs if applicable. Compose does not repair bind-mount permissions.

## First start and bootstrap

On an empty data directory, LGB requires `LGB_AUTH_ADMIN_PASSWORD` (minimum 12 characters, maximum 72 bytes) to create the first admin. Compose reads it from `$LGB_HOME/.env` through the base environment mapping. After the first admin is created, remove the password entry from that file; the `no-bootstrap.yml` override clears the key from the container environment. Do not delete persisted data to reset credentials.

Run from repository root. During `up`, the broker healthcheck verifies that the local TCP listener accepts connections; Compose waits for that healthy state before starting LGB. The healthcheck uses `nc`, which is present in the pinned broker image. It does not validate TLS; run the certificate preflight above before `up`, and rely on LGB's own TLS connection for runtime validation. The broker image is pinned by digest. Update it deliberately by inspecting the official `eclipse-mosquitto:2` tag, confirming the registry's manifest-list digest and supported platforms, then changing the pinned digest and retesting both platforms.

```bash
docker compose --env-file "$LGB_HOME/.env" config --quiet
docker compose --env-file "$LGB_HOME/.env" build lgb
docker compose --env-file "$LGB_HOME/.env" up -d
```

For the smoke check, keep output to status and error lines; never capture browser storage, cookies, authorization headers, or tokens. Use the UI for both login checks:

1. Confirm `docker compose --env-file "$LGB_HOME/.env" ps` reports Mosquitto and LGB healthy (LGB can take up to 30 seconds; its healthcheck runs `lgb status`); confirm `curl --fail --show-error --cacert "$LGB_HOME/https/ca.crt" https://localhost:8443/health` succeeds.
2. Open `https://localhost:8443/` in a fresh private/incognito browser session and sign in with the bootstrap admin. Confirm LGB connects to the broker by checking `docker compose --env-file "$LGB_HOME/.env" logs --tail=100 lgb mosquitto` for the LGB MQTT client session and no `x509` error; do not share unredacted logs.
3. Remove the `LGB_AUTH_ADMIN_PASSWORD` line from `$LGB_HOME/.env`, then recreate only LGB with both Compose files: `docker compose --env-file "$LGB_HOME/.env" -f docker-compose.yml -f docker/production/no-bootstrap.yml up -d --force-recreate lgb`. Open a new private/incognito session and sign in again. Do not reuse the first session; this checks a fresh login rather than a cached session.
4. Keep using both Compose files for future updates after the password has been removed; otherwise the base configuration interpolates an empty value. For example: `docker compose --env-file "$LGB_HOME/.env" -f docker-compose.yml -f docker/production/no-bootstrap.yml up -d`.

For HTTPS hostnames other than localhost, use that hostname in the URL and configure DNS/hosts accordingly. The broker is internal-only; external consumers should use a separately managed secured broker or a reviewed override with firewall restrictions, per-user credentials, TLS, and narrow ACLs. The ACL grants only user `lgb` read/write under the configured Sparkplug group `spBv1.0/lgb-production/#`; keep the ACL in sync if `mqtt.groupID` changes. Consumers need separate users and narrow topic rules.

### Troubleshooting: broker certificate `x509` errors

If LGB logs report that the certificate is not valid for `mosquitto`, confirm the broker certificate has a `DNS:mosquitto` subjectAltName and chains to the mounted MQTT CA. A common cause is a CN-only certificate; the preflight SAN check above rejects it. Correct the certificate and recreate Mosquitto so the new bind-mounted certificate is loaded. Do not disable hostname or CA verification.

## Prometheus metrics

`/metrics` answers 401 until you add a token of at least 16 characters to `$LGB_HOME/.env`, for example one from `openssl rand -hex 24`:

```dotenv
LGB_SERVER_METRICSTOKEN=<generated-token>
```

Recreate LGB with the same Compose files as any other update. Prometheus sends the value as a bearer token; the [README](../README.md#monitoring) has a scrape configuration. Compose publishes HTTPS on loopback only, so run Prometheus on the same host or reach LGB through your reverse proxy. [`examples/prometheus`](https://github.com/fgjcarlos/lgb/tree/main/examples/prometheus) has example alerts.

## Resetting a forgotten password

`LGB_AUTH_ADMIN_PASSWORD` is used only while `users.db` is empty. After the first start the persisted hash wins, so changing or regenerating the value in `$LGB_HOME/.env` does not reset the password. Do not delete persisted data to recover an account; reset the password instead. If the password entry has already been removed from `.env`, use the opt-in `docker/production/no-bootstrap.yml` override for the Compose commands below; it uses Compose's `!reset` tag to clear the variable from the container environment.

`lgb users reset-password` updates only the named user's password. Every other user, its role, and the historian are preserved. The user's open sessions end. The password is never passed on the command line: on a terminal it is prompted twice with hidden input, in a pipeline it is read from one line of stdin, and the existing policy still applies (at least 12 characters, at most 72 bytes).

The command writes directly to `users.db`, so the gateway must be stopped first; there is no lock detection.

1. Stop the gateway so nothing else holds the database:
   `docker compose --env-file "$LGB_HOME/.env" -f docker-compose.yml -f docker/production/no-bootstrap.yml stop lgb`
   For a native install, use `systemctl stop lgb`.
2. Run the reset. In Compose, `run` reuses the service's mounts, so the command sees `LGB_DATA_DIR` at `/var/lib/lgb`:
   `docker compose --env-file "$LGB_HOME/.env" -f docker-compose.yml -f docker/production/no-bootstrap.yml run --rm lgb users reset-password admin --config /etc/lgb/lgb.yaml`
   For a native install: `lgb users reset-password admin --config /path/to/lgb.yaml`.
3. Start the gateway again:
   `docker compose --env-file "$LGB_HOME/.env" -f docker-compose.yml -f docker/production/no-bootstrap.yml up -d`
4. Sign in with the new password and confirm the other accounts still work. Each reset appends a `user.password_reset` event to `<dataDir>/events.jsonl` with `username: "cli"` and the target user's ID.

## Audit trail

Sign-ins, administrative changes and tag writes are appended to `<dataDir>/events.jsonl` (mode `0600`). An admin can filter them by date, user and action on the **Audit log** page, or with `GET /api/audit` ([API reference](api/openapi.yaml)). User and action match exactly.

```yaml
audit:
  maxSizeMB: 10      # LGB_AUDIT_MAXSIZEMB, 1 to 1024; 0 or absent means 10
  retentionDays: 365 # LGB_AUDIT_RETENTIONDAYS, 0 to 36500; 0 keeps everything
```

Before an event would take `events.jsonl` over `maxSizeMB`, the gateway renames it to `events-<UTC timestamp>.jsonl` and starts a new one. Rotated files whose last event is older than `retentionDays` are deleted when the gateway starts and at each rotation, so an event is kept **at least** that long, often longer. Only files named that way are deleted. A file left over the limit by an earlier version is rotated at the first event and kept whole until its newest event expires.

If `events.jsonl` is deleted or moved while the gateway runs, it starts a new one at the next event. If the rename fails, the gateway logs a warning and keeps appending to the current file. If a new file cannot be opened, events are not stored and OPC UA writes are refused until it can. The `lgb users` commands append to the log but never rotate it.

An OPC UA write is recorded as `outcome=allow` before it reaches the PLC. If the PLC then rejects it, a second event with `outcome=failed` and the reason follows.

Back up `events*.jsonl` separately if you must keep events beyond the retention.

## Stale write rules

A write rule is stale when its PLC, or its tag in that PLC, no longer exists. Deleting a PLC deletes its rules, but rules of a removed tag are kept, and versions before that change also left the rules of deleted PLCs behind. A new PLC or tag with the same name would inherit them. `lgb doctor` (and the Diagnostics page) warns with their number as `acl-stale-rules`; an admin reviews and deletes them on the **Write ACL** page.

## Sessions

A session is one sign-in and its token refreshes. Signing out revokes it: its tokens are rejected even though they have not expired, and the user's other sessions keep working. An admin ends every session of a user with **End sessions** on the Users page (`DELETE /api/users/{id}/sessions`); changing the password, or deleting the user, does so too. Revocations are kept in `users.db`, so restoring an older copy of it also restores the sessions that were ended since that copy.

Upgrading signs nobody out. A copy of a token that was refreshed before the upgrade cannot be linked to its session: it lasts until it expires, or until the user's sessions are ended. Once upgraded, do not go back to an earlier version without changing `auth.jwtSecret`: it does not check revocations, so tokens signed out or cut off with **End sessions** that have not expired would work again.

## Managing users from the command line

`lgb users` works on `users.db` directly, with the rules of the API (password policy, at least one admin). Stop the gateway first and start it again afterwards, as in the steps above:

```text
lgb users list
lgb users create <username> --role admin|operator|viewer
lgb users delete <username>
lgb users set-role <username> <role>
lgb users reset-password <username>
```

`create` reads the password like `reset-password`. Every change is audited with `username: "cli"`; if the audit log cannot be opened, nothing is changed. No command creates a missing `users.db`: check `--data-dir` if it reports none.

## OPC UA access

```yaml
opcua:
  enabled: true
  host: "0.0.0.0"                # address to listen on
  port: 4840
  securityMode: "SignAndEncrypt" # None, Sign or SignAndEncrypt
  allowAnonymous: false          # LGB_OPCUA_ALLOWANONYMOUS, default true
  # certFile and keyFile: the server's RSA certificate and key, see SECURITY.md
```

**`allowAnonymous` is `true` by default** so that existing installations keep working. It is insecure: anyone who reaches the port reads every tag and writes the ones that are OPC UA-writable, whatever the Write ACL says. Set it to `false` to require a user. That needs `securityMode: SignAndEncrypt`; otherwise the gateway does not start.

### Security modes

The gateway accepts only the configured mode, with the `Basic256Sha256` policy for `Sign` and `SignAndEncrypt`. On a secured server an unencrypted channel can only ask for the endpoints.

The client certificate is **not** checked against a trust list: any client with an RSA certificate of 2048 to 4096 bits can open a secured channel. The certificate does not identify anyone; only the username does.

### Users

A client signs in with the username and password of a gateway user. Passwords are accepted on `SignAndEncrypt` only; in other modes a username is refused without looking at the password. The login limits are those of the web sign-in and are shared with it: a client retrying a wrong password also locks that user out of the web UI. Sign-ins are audited as `login` and `login_failed` with `source=opcua`, and every write carries the username and the client's IP address. `server.trustedProxies` does not apply to OPC UA.

| Session | Read, browse, subscribe | Write a tag |
|---------|-------------------------|-------------|
| Anonymous (only with `allowAnonymous: true`) | every tag | `writable` and `opcua_write_enabled` |
| `viewer`, `operator` or `admin` user | every tag | `writable`, `opcua_write_enabled`, and a **Write ACL** rule for the role |

No role may write without a rule, `admin` included.

A change of role or of the Write ACL applies to the next write. Deleting the user, changing the password or **End sessions** ends the user's OPC UA sessions and their subscriptions within a few seconds (the gateway checks every 2 seconds).

### Sessions

A session ends when it is idle longer than its timeout (the client's request, between 100 ms and 1 hour, otherwise 60 seconds) or when its connection is lost: a client that reconnects later than about 2 seconds gets a new session, as most do on their own. At most 500 sessions can be active, 400 of them anonymous so that these cannot lock the users out (more are refused with `BadTooManySessions`), and 100 can be waiting to sign in (the oldest is dropped). The publishing interval is at least 50 ms.

### Client setup

- Endpoint: `opc.tcp://<gateway name or address>:<port>`.
- **Discovery answers with the URL the client used**, so it also works with the default `host` (`0.0.0.0`), behind a published container port and by name.
- Security: the configured mode, policy `Basic256Sha256`, and a client application certificate with an RSA key. Configure the client to trust the server certificate.
- Authentication: username and password on `SignAndEncrypt`, or anonymous while it is allowed.

[`examples/opcua-client`](../examples/opcua-client) is a read-only anonymous client.

### Upgrading

- **`Sign` and `SignAndEncrypt` installations must reconfigure their clients.** Before this version these modes did not work with encrypted clients, and any client could connect without security. Each client must now use the configured mode with the `Basic256Sha256` policy; unencrypted clients are refused.
- Every request needs an activated session, bound to the channel it was opened on. Compliant clients are not affected.
- Anonymous clients of `None` installations keep working until `allowAnonymous` is set to `false`.

## Behind a reverse proxy

By default lgb trusts nobody: the login rate limit (20 attempts per minute per IP, IPv6 grouped by /64) and audit events use the TCP peer address, and `X-Forwarded-For` / `Forwarded` headers are ignored. Behind nginx, Traefik, or a load balancer every client would then share the proxy's address and its rate-limit bucket.

List the proxies' addresses as CIDRs in `server.trustedProxies` (or `LGB_SERVER_TRUSTEDPROXIES`, comma-separated):

```yaml
server:
  trustedProxies:
    - "10.0.0.0/8"
    - "fd00::/8"
```

Only when the peer is inside one of these CIDRs does lgb read the forwarding header, walking it right to left and using the first hop that is not itself a trusted proxy. `X-Forwarded-For` takes precedence; `Forwarded` (RFC 7239 `for=`) is used only when `X-Forwarded-For` is absent, so the proxy must append to or overwrite the header lgb reads (nginx `proxy_add_x_forwarded_for`, Traefik's default) and must not pass a client-supplied `X-Forwarded-For` through untouched while setting only `Forwarded`. An unparseable hop (for example `unknown`) stops the walk at the last trusted address. Never list a range that untrusted clients can connect from: any such client could then choose its own IP. The setting is read at startup; restart after changing it.

## Persistent data and operations

The host directory `LGB_DATA_DIR` is mounted at `/var/lib/lgb` and holds gateway state and the historian. It also holds `outbox.db`, the [tag changes waiting for the broker](sparkplug-outages.md), which can reach about 110 MB with the default `mqtt.queueMaxChanges`. Mosquitto persistence uses `mosquitto-data`, mounted at `/mosquitto/data` and writable by UID/GID `1883:1883`. Back up both and test restores before upgrades. LGB's own [backup](backup-restore.md#what-a-snapshot-contains) covers the databases, the audit trail and the configuration file, but not `outbox.db`, the `.env` values, the TLS and MQTT password files or the Mosquitto data. Its repository holds password hashes and whatever is written in the configuration file. `docker compose down` retains data; `down -v` removes the broker volume. Renew external certificates with permissions preserved and recreate the relevant service so replaced files are bind-mounted again. Review [Backup and restore](backup-restore.md) and the [repository security policy](https://github.com/fgjcarlos/lgb/blob/main/SECURITY.md) before production use.

## Retrying a failed image publication

The [Release workflow](https://github.com/fgjcarlos/lgb/blob/main/.github/workflows/release.yml) publishes two independent targets for each `vX.Y.Z` tag: the GitHub Release (archives and checksums) and the container image on GHCR. Use this procedure when the GitHub Release succeeded but the image build or push failed, for example on a registry outage or a failed multi-platform build. The retry rebuilds and pushes only the image; it never deletes, recreates or modifies the GitHub Release, its archives or its checksums.

1. Open **Actions** → **Release** → **Run workflow**.
2. Select the existing tag `vX.Y.Z` in **Use workflow from**, then run it. The tag is the branch selector for a dispatch: choosing a branch instead publishes nothing, because the `image` job only runs for `refs/tags/v*` and the other jobs only run for tag pushes or pull requests.
3. Wait for the `image` job to finish. It runs the same QEMU/Buildx setup and the same pinned actions as the release job's image step, with package write access and read-only repository contents.

Verify that the original tag now resolves to both platforms:

```bash
docker buildx imagetools inspect ghcr.io/fgjcarlos/lgb:vX.Y.Z
```

The output lists a `linux/amd64` and a `linux/arm64` manifest under `ghcr.io/fgjcarlos/lgb:vX.Y.Z`. Do not create a new tag, and do not delete or re-upload the GitHub Release to recover the image: the retry is independent of it.
