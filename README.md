# Auto-backup for ghcr.io/fadlee/firebird25:v2.5.9-sc

This is **not** a new Firebird image. It adds `fbbackup`, a single Go binary,
on top of `ghcr.io/fadlee/firebird25:v2.5.9-sc`: scheduled `gbak` backups to local
folders and S3-compatible storage, retention, restore verification, alerts and
a web UI. The upstream entrypoint is only wrapped, so SYSDBA setup, database
auto-creation and auto-restore from `/firebird/restore` work as before.

> Coming from 1.x? Read [Upgrading from 1.x](#upgrading-from-1x) first: without
> a UI password the new version does not start backing up.

## Quick start

Set the passwords in `docker-compose.yml`, then:

```bash
docker compose up -d --build
```

Open `http://localhost:8080/` and log in. On first start a plan named
`default` backs up every `*.fdb` and `*.BJDB` in `/firebird/data` each day at
02:00 to `/firebird/backups`.

## Environment variables

All variables of the base image (`ISC_PASSWORD`, `FIREBIRD_DATABASE`,
`TZ`, ...) keep working.

| Variable | Default | Description |
|---|---|---|
| `BACKUP_UI_PASSWORD` | (empty) | Password for the web UI and for API Basic auth. Required while the UI is enabled, unless `BACKUP_API_TOKEN` is set. |
| `BACKUP_UI_USER` | `admin` | UI user name. |
| `BACKUP_API_TOKEN` | (empty) | Bearer token for the API. More tokens can be created in Settings. |
| `BACKUP_UI_ENABLED` | `true` | `false` runs only the scheduler; no port is opened. |
| `BACKUP_UI_PORT` | `80` | Port inside the container. |
| `BACKUP_SECRET_KEY` | (empty) | 32 bytes as base64 or hex (`openssl rand -base64 32`). Required to store S3 keys and webhook secrets. Keep a copy: with another key the stored secrets cannot be read and must be entered again. |
| `BACKUP_TRUSTED_PROXY` | (empty) | IP or CIDR of your reverse proxy, see [Behind a reverse proxy](#behind-a-reverse-proxy). |
| `BACKUP_STATE_DIR` | `/firebird/backup-admin` | Catalog database, job logs and staging files. |
| `BACKUP_USER` | `SYSDBA` | Firebird user used by `gbak`. |
| `BACKUP_PASSWORD` | (from `SYSDBA.password`) | Password of `BACKUP_USER`. |
| `BACKUP_ROLE` | `RDB$ADMIN` | Role passed to `gbak`. |

The next variables are read **only on the first start**, to create the
`default` plan. Afterwards change the plan in the UI.

| Variable | Default | Description |
|---|---|---|
| `BACKUP_CRON` | `0 2 * * *` | Schedule. |
| `BACKUP_RETENTION_DAYS` | `7` | Keep backups this many days; the newest 3 of each database are always kept. |
| `BACKUP_DATABASES` | (empty = all) | Comma-separated database file names. |
| `TZ` | `UTC` | Timezone of the schedules. |

The 1.x names `BACKUP_API_USER`, `BACKUP_API_PASSWORD` and `BACKUP_API_PORT`
are still accepted. `BACKUP_API_ENABLED` and `BACKUP_API_MAX_LOG_BYTES` are
ignored.

## What you manage in the web UI

- **Plans**: which databases, the cron schedule, one retention rule per
  destination, restore verification, timeout and staleness threshold. Changing
  a retention rule shows what would be deleted before you save.
- **Jobs**: history, live log, cancel.
- **Backups**: download, keep forever, verify, delete, copy a restore command.
- **Destinations**: local folders (also NFS or SMB mounts) and S3.
- **Alerts**: webhooks and their delivery history.
- **Settings**: global options, API tokens, configuration export and import,
  import of 1.x backups. **Audit log**: who did what.

A backup is written to a staging folder, compressed, checksummed, then copied
to every destination with a `.sha256` file next to it. If one destination
fails, the job is `partial` and the others keep their copy. Retention never
removes the newest successful backup of a database, nor a pinned one, and ad
hoc backups are not rotated.

A run missed while the container was down is executed once on the next start,
if it is younger than the plan's catch-up window (24 hours by default).

## S3 destinations

Works with AWS S3 and compatible servers (RustFS, MinIO, Cloudflare R2, ...).

1. Set `BACKUP_SECRET_KEY`.
2. Create the bucket. The key pair needs to list, read, write and delete
   objects in it.
3. In **Destinations → New destination**, enter the endpoint as `host[:port]`
   without `https://`, the region, bucket and prefix. Self-hosted servers
   usually need **path-style** addressing; switch **TLS** off only for plain
   HTTP on a trusted network.
4. **Test connection** writes, reads and deletes a probe file.
5. Add the destination to a plan.

Give each server its own prefix when they share a bucket.

## Alerts

Telegram: create a bot with [@BotFather](https://t.me/BotFather), send the bot
a message (or add it to a group), and find the chat id in
`https://api.telegram.org/bot<token>/getUpdates`. In **Alerts → New alert**
choose `telegram`, enter the chat id and the bot token, save, then **Send
test**.

Also supported: Slack, Discord, Google Chat, and a generic JSON webhook. The
generic one is signed: `X-Fbbackup-Signature: sha256=<HMAC-SHA256 of the
body>`, with the event name in `X-Fbbackup-Event`.

Events: `job.failed`, `job.partial`, `job.recovered`, `schedule.missed`,
`backup.stale`, `disk.low`, `verify.failed` (on by default), `job.succeeded`
and `retention.deleted` (off by default). Alert text is English or Indonesian.

## Command line

```bash
docker exec firebird25 fbbackup run --plan default
docker exec firebird25 fbbackup run --db mydb.fdb --dest local
docker exec firebird25 fbbackup jobs
docker exec firebird25 fbbackup list --db mydb.fdb
docker exec firebird25 fbbackup verify --backup 12
docker exec firebird25 fbbackup export > config.json
```

Exit codes: `0` success, `1` failed, `2` partial, `75` skipped or locked.

## API

JSON under `/api/v1`, with `Authorization: Bearer <token>` or Basic auth.

```bash
curl -H "Authorization: Bearer $TOKEN" -X POST http://localhost:8080/api/v1/plans/1/run
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/api/v1/jobs/1
```

- `GET /health` (no auth), `GET /databases`, `GET /audit`
- `GET|POST /plans`, `GET|PUT|DELETE /plans/{id}`,
  `POST /plans/{id}/run`, `POST /plans/{id}/retention-preview`
- `POST /backups/run`, `GET /backups`, `PATCH|DELETE /backups/{id}`,
  `GET /backups/{id}/download`, `POST /backups/{id}/verify`
- `GET /jobs`, `GET /jobs/{id}`, `GET /jobs/{id}/log`, `POST /jobs/{id}/cancel`
- `GET|POST /destinations`, `PUT|DELETE /destinations/{id}`,
  `POST /destinations/{id}/test`
- `GET|POST /webhooks`, `PUT|DELETE /webhooks/{id}`,
  `POST /webhooks/{id}/test`, `GET /webhooks/{id}/deliveries`
- `GET|PUT /settings`, `GET /config/export`, `POST /config/import`,
  `POST /import-legacy` (`?dry_run=true` to preview)

## Behind a reverse proxy

Do not expose the port to the internet without TLS; the compose file binds it
to `127.0.0.1`. The proxy must:

- keep the `Host` header (the CSRF check compares it with `Origin`),
- send `X-Forwarded-Proto` and `X-Forwarded-For`.

Set `BACKUP_TRUSTED_PROXY` to the address the proxy connects from. Without it
the forwarded headers are ignored: all clients share one address for the login
rate limit (5 failures lock logins for 15 minutes) and in the audit log, and
the session cookie is not marked `Secure`.

## Backup user

`BACKUP_USER` needs the `RDB$ADMIN` role on every database being backed up. The
grant is stored in the database itself, so use `isql`, once per database, as
`SYSDBA` or the owner:

```bash
docker exec -it firebird25 bash
source /firebird/etc/SYSDBA.password
/usr/local/firebird/bin/isql /firebird/data/mydb.fdb -user "$ISC_USER" -password "$ISC_PASSWD"
```

```sql
GRANT RDB$ADMIN TO <backup-user>;
COMMIT;
```

## Restore

Backups are logical `gbak` backups, gzipped. Always restore to a **new** file,
check it, and only then point the application at it. Never restore over a live
database.

**From a local destination.** The files are in `/firebird/backups` (or the
folder of the destination). The **Backups** page has a *Copy restore command*
button.

**From S3.** Download the file from the **Backups** page, or with any S3
client, then copy it into the container:

```bash
aws s3 cp s3://my-bucket/server-1/mydb/mydb_20260101_020000.fbk.gz .
aws s3 cp s3://my-bucket/server-1/mydb/mydb_20260101_020000.fbk.gz.sha256 .
sha256sum -c mydb_20260101_020000.fbk.gz.sha256
docker cp mydb_20260101_020000.fbk.gz firebird25:/tmp/
```

**Then, inside the container** (`docker exec -it firebird25 bash`):

```bash
gunzip -c /tmp/mydb_20260101_020000.fbk.gz > /tmp/restore.fbk
/usr/local/firebird/bin/gbak -c -user SYSDBA -password '<password>' \
  /tmp/restore.fbk /firebird/data/mydb_restored.fdb
rm /tmp/restore.fbk
```

The upstream entrypoint also restores `.fbk` files placed in
`/firebird/restore` at container start, when the matching database does not
exist yet.

## Stopping the container

On `docker stop` a running backup is cancelled, its staging files are removed,
and Firebird is shut down cleanly. Docker waits 10 seconds by default; large
databases need more, so the compose file sets `stop_grace_period: 60s` (use
`--stop-timeout` with `docker run`).

## Upgrading from 1.x

Breaking changes:

- **The container needs `BACKUP_UI_PASSWORD`** (or `BACKUP_API_TOKEN`), or
  `BACKUP_UI_ENABLED=false`. Without one of these `fbbackup` refuses to start,
  keeps retrying, and **no backups are made**; Firebird keeps running. Check
  `docker logs` after upgrading.
- The web UI is now on by default. It is reachable only if you publish the port.
- The `/api/*` endpoints are replaced by `/api/v1/*`.
- The default web port is now 80 (1.x and 2.0.0 used 8080). Publish port 80,
  for example `127.0.0.1:8080:80`, or set `BACKUP_UI_PORT=8080`.
- `backup.sh`, cron and `/var/log/firebird-backup.log` are gone; use
  `fbbackup run`, the Jobs page and `docker logs`.
- `BACKUP_CRON`, `BACKUP_RETENTION_DAYS` and `BACKUP_DATABASES` only seed the
  first start.
- A data folder without any database now fails the job instead of succeeding.

Existing files in `/firebird/backups` are left alone. To put them under
retention, import them (dashboard prompt, or **Settings → Legacy backups**);
the list is shown before anything is imported.

**Rollback.** Change the image tag back to your last 1.x tag. The 1.x script
ignores `/firebird/backup-admin`, but it rotates every backup in
`/firebird/backups` by its own `BACKUP_RETENTION_DAYS`, including those made by
2.x, so set that value high enough first.

## Volume

Still a single `/firebird` volume: databases in `data/`, backups in
`backups/`, state in `backup-admin/`. A backup on the same disk does not
protect against losing the disk, so add an S3 destination or snapshot the
volume elsewhere. S3 backups cannot be re-imported into an empty catalog; keep
a configuration export and restore from the bucket by hand if the volume is
lost.

## Development

```bash
go test ./...                # no Firebird needed
tests/integration.sh         # real Firebird and RustFS; needs docker, curl, python3
```

The specification is in [SPEC-v2.md](SPEC-v2.md).
