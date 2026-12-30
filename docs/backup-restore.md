# Backup restore runbook

LGB backs up with [restic](https://restic.net) (see [ADR-0008](adr/0008-backups.md)). This runbook covers
restoring a snapshot on the same host and on a different host.

## What a snapshot contains

Before each backup, LGB rebuilds `<dataDir>/backup-tmp` and backs up that directory. The files have the
same names as the live ones, so a restore is a copy.

| File | Content |
|------|---------|
| `lgb.db` | Historian. Included also with `historian.retentionDays: 0`, if the file exists. |
| `plcs.db` | PLCs and tags |
| `acl.db` | Write rules |
| `users.db` | Users and their password hashes |
| `events.jsonl`, `events-*.jsonl` | Audit trail |
| `lgb.yaml` | The configuration file given with `--config`, whatever its name is |

The databases are consistent copies (`VACUUM INTO`); the gateway can keep running. A database that does
not exist is left out. A configuration file that cannot be read fails the backup.

> **The repository holds password hashes and secrets.** It contains the password hashes of all users and
> every secret written in the configuration file, such as the JWT secret, the MQTT password, the metrics
> token and the repository passwords. restic encrypts the repository: protect its password, and treat
> every restored file as confidential.

**Not included**, back these up yourself:

- Secrets given by environment variable (`LGB_...`), for example those in the Compose `.env` file.
- TLS certificates and keys, and the file named by `mqtt.passwordFile`.
- The [Sparkplug store-and-forward queue](sparkplug-outages.md) (`outbox.db`).

Keep the repository URL and password outside the backup: without them, no snapshot can be read.

`backup-tmp` stays on disk between backups, with mode `0700` (files `0600`). It needs as much space as
the databases and the audit trail together.

## Safety model: restore to a path, then swap manually

A restore never writes into the live data directory. It goes into a new or empty directory, and you swap
files while the gateway is stopped. This keeps a running gateway from reading a half-restored database,
and you can inspect the result before it goes into service.

## Backup checks and manual commands

Configure `backup.repos` with a repository URL and password stored in protected configuration. Set `backup.interval` for scheduled backups. The Compose example does not configure a backup destination; mount a protected, site-specific copy of its LGB configuration and provision any storage/credentials required by your backend before relying on backups.

Use the **Backup** UI to trigger a snapshot on a running gateway: click **Trigger backup**, then confirm with **Start backup**. It runs the same steps as the schedule, never at the same time as a scheduled run, and is audited as `backup.trigger`. Use `lgb backup run --config /path/to/lgb.yaml` from an instance with access to the configured data directory and restic. Run it as the user of the gateway. Two backups never run at once: the second one fails and says so. On a running gateway with a large historian, prefer the UI: the command reads the historian through a second connection, which delays the gateway's writes. Confirm the command succeeds and the repository contains a fresh snapshot. Run `lgb backup check --config /path/to/lgb.yaml` to check all configured repositories. For direct restic commands, keep the repository password in a protected file (mode `0600`) and use `RESTIC_PASSWORD_FILE`; do not export or print the password:

```bash
RESTIC_PASSWORD_FILE=/secure/path/restic-password restic -r '<repository URL>' snapshots
RESTIC_PASSWORD_FILE=/secure/path/restic-password restic -r '<repository URL>' check
```

`check` verifies repository integrity; it does not prove the gateway can start from the restored files. Perform a test restore periodically.

## Restore from the UI

1. Sign in as an **admin** and open **Backup**.
2. In **Snapshots**, click **Restore** on the snapshot you want. The list comes from the first repository
   in `backup.repos`.
3. Enter an absolute destination path. The directory must be missing or empty, and the gateway process
   must be able to write to it, for example `/var/lib/lgb-restore/2026-11-23`.
4. Type the snapshot ID to confirm, then click **Restore**.
5. The Snapshots card shows **Restoring** until restic finishes, then **Restore succeeded** or
   **Restore failed** with the restic error.

Each accepted restore is written to the audit log as `backup.restore`, with the admin user, the client IP
and `repo=<index> snapshot=<id> destination=<path>`.

The API equivalent is `POST /api/backup/restore` with `{"repo": 0, "snapshot_id": "<id>", "destination":
"<path>"}`. `repo` is the 0-based index into `backup.repos`. Progress is reported in the `restore` field of
`GET /api/backup/status`. See [openapi.yaml](api/openapi.yaml).

restic keeps the original absolute path under the destination. A snapshot taken with
`gateway.dataDir: /data` restores the files to `<destination>/data/backup-tmp/`.

## Put the restored files into service

Run these commands in a shell as root (or as the user of the gateway), one at a time, and stop if one
fails. Set the three paths first:

```bash
DATA=/var/lib/lgb                                    # dataDir of this host
CONFIG=/etc/lgb/lgb.yaml                             # configuration file of this host
RESTORED=/var/lib/lgb-restore/var/lib/lgb/backup-tmp # <destination>/<old dataDir>/backup-tmp
```

1. Stop the gateway: `systemctl stop lgb` or `docker stop <container>`.
2. Keep a rollback copy of every file that will be replaced, and move the leftovers away with it
   (`-wal`, `-shm`, `-journal`, `outbox.db*`): they must not be applied to the restored files.

   ```bash
   mkdir -p -m 700 "$DATA"
   mkdir -m 700 "$DATA/pre-restore"
   cd "$DATA"
   for f in lgb.db* plcs.db* acl.db* users.db* events.jsonl events-*.jsonl outbox.db*; do
     if [ -e "$f" ]; then mv "$f" pre-restore/; fi
   done
   if [ -e "$CONFIG" ]; then cp -p "$CONFIG" "$CONFIG.pre-restore"; fi
   ```

3. Copy the restored files. `-p` keeps the modification times, which decide the audit retention.

   ```bash
   cp -p "$RESTORED"/*.db "$RESTORED"/events*.jsonl "$DATA"/
   cp -p "$RESTORED"/lgb.yaml "$CONFIG"
   ```

   Check the restored configuration: `gateway.dataDir`, addresses and file paths must be right for this
   host.
4. Set owner and mode. The owner is the user that runs LGB, here `lgb`; for Compose it is `65532:65532`
   (or the daemon's mapped IDs), on the files in the host `LGB_DATA_DIR`.

   ```bash
   chown lgb:lgb "$DATA" "$DATA"/*.db "$DATA"/events*.jsonl "$CONFIG"
   chmod 600 "$DATA"/*.db "$DATA"/events*.jsonl
   ```

   The gateway must be able to read the configuration file. Give it the owner and mode it had before
   (`ls -l "$CONFIG.pre-restore"`).
5. Start the gateway. Sign in, then check `lgb doctor`, the PLCs, the write rules, the users, the audit
   log, the historian view and the application logs. Keep `pre-restore` and the restore directory until
   you accept the recovered gateway.

### Roll back

Stop the gateway, then:

```bash
cd "$DATA"
mkdir -m 700 failed-restore
for f in lgb.db* plcs.db* acl.db* users.db* events.jsonl events-*.jsonl outbox.db*; do
  if [ -e "$f" ]; then mv "$f" failed-restore/; fi
done
mv pre-restore/* .
if [ -e "$CONFIG.pre-restore" ]; then cp -p "$CONFIG.pre-restore" "$CONFIG"; fi
```

Start the gateway and investigate.

### Snapshots of earlier versions

Earlier versions backed up only the historian, as `backup-tmp/lgb-snapshot.db`. Such a snapshot restores
only the historian: keep the other files of the host. Stop the gateway, then:

```bash
mkdir -p -m 700 "$DATA"
mkdir -m 700 "$DATA/pre-restore"
cd "$DATA"
for f in lgb.db*; do if [ -e "$f" ]; then mv "$f" pre-restore/; fi; done
cp -p "$RESTORED"/lgb-snapshot.db "$DATA"/lgb.db
```

Then set owner and mode of `lgb.db` as above and start the gateway.

To undo it, do not use [Roll back](#roll-back), which moves every file. Stop the gateway, then:

```bash
cd "$DATA"
mkdir -m 700 failed-restore
for f in lgb.db*; do if [ -e "$f" ]; then mv "$f" failed-restore/; fi; done
mv pre-restore/lgb.db* .
```

## Restore on another host

Use this to recover after losing a host. The steps assume the old gateway is unreachable.

1. Install LGB on the new host ([deployment](deployment.md)), including the `restic` binary. The Docker
   image ships it.
2. Have at hand the repository URL and password, and the items that are not in the snapshot. Do not
   start the gateway if the old host may still be running with the same PLCs or the same repository.
3. Restore the snapshot, with one of the following:
   - **CLI** (no running gateway is needed):

     ```bash
     RESTIC_PASSWORD_FILE=/secure/path/restic-password restic -r '<repository URL>' snapshots
     RESTIC_PASSWORD_FILE=/secure/path/restic-password restic -r '<repository URL>' restore <snapshot-id> --target /var/lib/lgb-restore
     ```

   - **UI:** start the gateway with a configuration that has `backup.repos`, and an empty `dataDir`. Sign
     in as admin and [restore](#restore-from-the-ui) into a directory outside `dataDir`.
4. Follow [Put the restored files into service](#put-the-restored-files-into-service). It replaces the
   configuration file and, after a UI restore, the new databases of this host.
5. Keep the scheduled backups pointed at the same repository. `restic snapshots` lists the new host's
   hostname from its first backup on.
