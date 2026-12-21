# Firebird Auto-Backup v2 (`fbbackup`) — Specification

Status: proposal
Supersedes: `backup.sh`, the cron setup in `docker-entrypoint-wrapper.sh`, and
`SPEC-webadmin.md` (the current `admin-api`).

## Goal

Replace the bash + cron backup system and the small admin API with a single Go
binary, `fbbackup`, that runs inside the existing Firebird 2.5 container and
owns everything about backups:

- discovers the databases in `/firebird/data`;
- lets the admin choose, from a web UI, which databases to back up, when, where
  to (local folder and/or S3-compatible storage), and how long to keep them;
- runs the schedule in-process (no system cron);
- alerts through webhooks (Telegram first);
- verifies weekly that backups actually restore.

`gbak` stays the backup engine. Go runs it directly with `exec.Command`, never
through a shell. Rewriting the backup itself is out of scope: a silently broken
backup is the costliest failure this system can have.

## Decision log

Settled in the design interview (2026-12-21):

| # | Topic | Decision |
|---|---|---|
| 1 | Source of truth | SQLite, edited from the UI. Legacy env vars only seed the first boot. JSON export/import. Admin credentials and the master key stay in env. One server only. |
| 2 | Destinations | Local folder (an NFS/SMB mount counts as local) and S3-compatible via `minio-go`. A plan may send to several destinations. |
| 3 | Secrets | AES-256-GCM with `BACKUP_SECRET_KEY`. No key, no S3 or webhook secrets saved. Secrets are never returned to the browser and never exported. No object lock. |
| 4 | Pipeline | `gbak` → local staging file → gzip + SHA-256 → every destination. Free-space pre-check. Upload retried 3× with backoff. gzip only. Streaming mode deferred. |
| 5 | Retention | GFS (keep-all window + daily/weekly/monthly) plus "always keep the last N", per plan × destination. Safety rules are mandatory. Legacy backups imported by a manual button. |
| 6 | Webhooks | Events as listed below. Generic JSON signed with HMAC-SHA256, plus presets: Telegram (first), Slack, Discord, Google Chat. Retry, test button, delivery history, dedup, "recovered" events. Global, with optional event and plan filters. |
| 7 | Auth | One admin from env. Named API tokens created in the UI (hashed, revocable). Login rate limit, audit log, type-to-confirm for destructive actions. VPN-only access: no TOTP, TLS at a reverse proxy. |
| 8 | Concurrency | One global FIFO job queue. A plan already queued or running is skipped, not stacked. Cancel and timeout (default 6 h). Catch-up for runs missed by < 24 h. Weekly restore verification is in phase 1. Timezone set in the UI. |
| 9 | Process model | The bash wrapper stays PID 1, trimmed (no cron, no env file). It starts `fbbackup` and restarts it on crash. CLI in the same binary. `BACKUP_API_ENABLED` removed; `BACKUP_UI_ENABLED=false` turns off only HTTP. |
| 10 | Restore | Phase 2: restore to a new file only, never over the live database. Copying to another server is by download. Phase 1 offers "copy restore command". |
| 11 | UI | Go `html/template` + htmx + Alpine.js, vendored (no CDN, no Node). Separate JSON API for automation. English UI, configurable alert language. No `/metrics`. |
| 12 | Migration and quality | Seed a default plan from legacy env. Legacy files are imported only on request. Tag the bash version for rollback. Unit + integration tests (Firebird 2.5 + MinIO) in CI. Job history and audit kept 90 days. Binary `fbbackup`, image name unchanged. |

## Scope

### Phase 1

- database discovery;
- plans: databases, schedule, destinations, retention, verification;
- in-process scheduler with catch-up;
- global job queue with cancel and timeout, live gbak log over SSE;
- local and S3 destinations, with connection test;
- backup catalog, download (local streamed, S3 presigned URL), delete, keep forever;
- GFS retention with preview;
- weekly restore verification;
- webhooks: generic JSON + Telegram, Slack, Discord, Google Chat presets;
- named API tokens, login rate limit, audit log;
- settings: timezone, staging folder, history retention, alert language;
- JSON export/import of configuration (no secrets);
- manual import of legacy backups;
- CLI;
- migration from the bash version.

### Phase 2

- restore to a new file from the UI (local or S3 source);
- streaming mode (`gbak` to stdout to S3 multipart) for databases larger than free disk.

### Later, only if needed

- SFTP or rclone destination;
- multiple users and roles;
- `fbbackup` as PID 1 (no bash at all);
- `nbackup` incremental backups;
- S3 object lock.

### Out of scope

- replacing `gbak` with a Go Services API client;
- restoring over the live database;
- SQL console or any database administration;
- managing more than one server.

## Runtime configuration (env)

Env holds only what must not be editable from the UI, plus first-boot seeds.

| Variable | Default | Purpose |
|---|---|---|
| `BACKUP_UI_USER` | `admin` | Admin username. `BACKUP_API_USER` is accepted as an alias. |
| `BACKUP_UI_PASSWORD` | — | Admin password. `BACKUP_API_PASSWORD` is accepted as an alias. |
| `BACKUP_API_TOKEN` | — | Legacy static token, still accepted. New tokens are created in the UI. |
| `BACKUP_SECRET_KEY` | — | 32-byte key (base64 or hex) that encrypts stored secrets. Without it, S3 destinations and webhook secrets cannot be saved. |
| `BACKUP_UI_ENABLED` | `true` | `false` keeps the scheduler running without HTTP. |
| `BACKUP_UI_PORT` | `8080` | HTTP port. `BACKUP_API_PORT` is accepted as an alias. |
| `BACKUP_STATE_DIR` | `/firebird/backup-admin` | SQLite database, staging folder, socket. |
| `BACKUP_TRUSTED_PROXY` | — | CIDR whose `X-Forwarded-For`/`-Proto` headers are trusted (for rate limiting and the `Secure` cookie flag). |
| `BACKUP_CRON`, `BACKUP_DATABASES`, `BACKUP_RETENTION_DAYS`, `BACKUP_USER`, `BACKUP_PASSWORD`, `BACKUP_ROLE`, `TZ` | as today | First-boot seed only (see Migration). Ignored afterwards, with a log warning. `BACKUP_USER`/`BACKUP_PASSWORD`/`BACKUP_ROLE` also remain the Firebird credential override (see Firebird credentials). |

Startup fails when neither an admin password nor any token is set and the UI
is enabled.

## Process and container model

```
docker-entrypoint-wrapper.sh (PID 1, bash, trimmed)
├── fbbackup serve       restarted with backoff (1 s → 60 s) if it exits
└── jacobalberty docker-entrypoint.sh → fbguard → fbserver
```

The wrapper keeps its current responsibilities: completing a partial legacy
volume, removing the stale pidfile, starting Firebird in the background,
graceful shutdown. It loses: writing `/etc/firebird-backup.env`, writing
`/etc/cron.d/firebird-backup`, starting `cron`.

On SIGTERM the wrapper signals `fbbackup` first. `fbbackup` stops accepting
jobs, cancels the running `gbak` (removing its staging files), marks the job
`cancelled`, and exits within 10 s. Then Firebird is shut down as today.

`fbbackup` runs as root, like cron does today. The staging folder must be
writable by the `firebird` user, because `gbak -c` (verification) creates the
database through `fbserver`.

The Dockerfile drops `cron`, `backup.sh`, and the `admin-api` binary, and adds
`fbbackup`.

## Firebird credentials

The same order as `backup.sh`:

1. `BACKUP_USER` / `BACKUP_PASSWORD` from env, if set;
2. otherwise `ISC_USER` and `ISC_PASSWD` (or `ISC_PASSWORD`) parsed from
   `/firebird/etc/SYSDBA.password`;
3. role from `BACKUP_ROLE`, default `RDB$ADMIN`.

`SYSDBA.password` is a shell-sourced file whose values may be written with
`printf %q`. The parser must accept the plain `KEY=value` form written by the
upstream entrypoint and the `%q`-quoted forms written by the wrapper
(backslash escapes and `$'...'`), with test cases for both. It does not run a
shell.

Firebird credentials are not editable in the UI (phase 1). The UI shows where
they came from, never the password.

## Data model (SQLite)

SQLite via `modernc.org/sqlite` (pure Go), WAL mode, at
`$BACKUP_STATE_DIR/fbbackup.db`, mode 0600. Migrations are numbered and run at
startup.

| Table | Main columns |
|---|---|
| `settings` | key, value (timezone, staging dir, history days, alert language, disk factor, …) |
| `plans` | id, name, enabled, databases (JSON list, or `*` = everything discovered), cron, timezone, destination ids, verify mode (`off`/`every`/`weekly`), catch-up window, timeout, created/updated |
| `plan_destinations` | plan id, destination id, retention JSON |
| `destinations` | id, name, kind (`local`/`s3`), config JSON (path; or endpoint, region, bucket, prefix, path-style, TLS), encrypted secret blob |
| `jobs` | id, plan id (null = ad hoc), trigger (`schedule`/`catchup`/`manual`/`cli`/`api`), status, queued/started/finished, error, log path |
| `job_items` | job id, database, status, gbak exit code, size, sha256, staging duration |
| `backups` | id, job id, plan id, database, destination id, object key/path, size, sha256, created_at, keep_forever, imported, verified_at, verify_status, deleted_at |
| `webhooks` | id, name, kind (`generic`/`telegram`/`slack`/`discord`/`gchat`), URL or chat id, encrypted secret, event filter, plan filter, language, enabled |
| `webhook_deliveries` | id, webhook id, event, status code, error, attempt, sent_at |
| `alert_state` | key (event + plan + database), last state, last sent (for dedup and "recovered") |
| `api_tokens` | id, name, sha256 hash, created, last used, revoked |
| `audit_log` | time, actor (admin or token name), action, target, details JSON, remote IP |
| `schedule_state` | plan id, last scheduled fire time handled |

## Database discovery

Discovery scans `/firebird/data` (not recursive) for `*.fdb` and `*.BJDB`, the
same rule as `backup.sh`. For each file the UI shows size, modification time,
the plans that include it, the last successful backup per destination, and a
"stale" badge. It is re-scanned on page load and before every job.

A plan stores database file names. A named database that no longer exists makes
that job item fail with "database file not found" and raises `job.failed` or
`job.partial`, unlike today's silent `SKIP`. `*` means everything discovered at
run time.

## Scheduler

- Standard 5-field cron (`robfig/cron/v3` parser), evaluated in the plan's
  timezone (default: the global setting, seeded from `TZ`).
- The plan form shows the next 5 run times, with timezone, before saving.
- Changing a plan reloads only that plan's entry.
- `schedule_state` stores the last fire time each plan has handled.

**Catch-up.** At startup, for each enabled plan, compute the most recent fire
time after the stored one:

- if one was missed by less than the plan's catch-up window (default 24 h),
  enqueue one `catchup` job, however many runs were missed;
- if it is older, raise `schedule.missed` and enqueue nothing.

## Job queue

- One global FIFO queue, one job running at a time.
- A job is one plan run: every database in the plan, one after another.
- When a plan fires while the same plan is queued or running, the new run is
  recorded as `skipped` with reason `already queued`.
- "Run now" on a plan, or an ad hoc backup of chosen databases with chosen
  destinations, goes through the same queue.
- Cancel: queued jobs are removed. A running job gets SIGTERM to `gbak` (SIGKILL
  after 10 s), staging files are deleted, and the job becomes `cancelled`.
- Timeout per plan (default 6 h) behaves like cancel, with status `timeout`.
- Job statuses: `queued`, `running`, `succeeded`, `partial`, `failed`,
  `skipped`, `cancelled`, `timeout`.
- The CLI talks to the running server through a Unix socket
  (`$BACKUP_STATE_DIR/fbbackup.sock`, root only). If the server is down,
  `fbbackup run` takes an exclusive `flock` on `$BACKUP_STATE_DIR/run.lock`
  (which the server also holds while running a job) and runs the job itself.

## Backup pipeline (per database)

1. **Pre-check.** Free space on the staging folder ≥ database size × disk factor
   (default 1.2; weekly verification needs about the size of the database
   again). Otherwise the item fails with a clear message and `disk.low` is raised.
2. **gbak.** Same options as today:
   ```
   gbak -b -user <u> -password <p> -role <r> -garbage_collect -verbose \
        /firebird/data/<db> <staging>/<job>/<base>_<YYYYMMDD_HHMMSS>.fbk
   ```
   The password is passed as an argument, as today. stdout and stderr go to the
   job log, streamed to the UI over SSE. The timestamp uses the plan's timezone.
3. **Compress.** gzip in Go, computing SHA-256 while writing `.fbk.gz`. Remove
   the `.fbk`.
4. **Deliver.** For each destination, one after another:
   - local: copy to a temporary name in the target folder, fsync, rename;
   - S3: `PutObject` (multipart for large files) with metadata `sha256`,
     `database`, `plan`, `job`, retried 3× with backoff (5 s, 30 s, 2 min).

   A failed destination does not stop the others.
5. **Catalog.** One `backups` row per successful destination.
6. **Retention.** For each destination that received the new backup, apply that
   plan × destination's retention.
7. **Clean up.** Remove the staging folder of the job.

Object naming, the same for both kinds:
`<prefix>/<base>/<base>_<YYYYMMDD_HHMMSS>.fbk.gz`, with a sibling
`.fbk.gz.sha256` file in `sha256sum` format. For the local default destination
`/firebird/backups` the prefix is empty and there is no `<base>/` folder, so
the layout stays compatible with today's (and with a rollback).

A job is `succeeded` when every item reached every destination, `failed` when
nothing reached any destination, and `partial` otherwise.

## Destinations

```go
type Destination interface {
    Put(ctx context.Context, key string, r io.Reader, size int64, meta Meta) error
    List(ctx context.Context, prefix string) ([]Object, error)
    Open(ctx context.Context, key string) (io.ReadCloser, error) // local download, phase 2 restore
    PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) // S3 only
    Delete(ctx context.Context, key string) error
    Test(ctx context.Context) error // write, read, and delete a small probe object
    FreeSpace() (int64, bool) // local only
}
```

- **Local:** absolute path, created if missing. Must not be inside
  `/firebird/data` or the staging folder.
- **S3:** endpoint, region, bucket, prefix, path-style toggle, TLS toggle,
  access key, secret key. Works with AWS, MinIO, R2, Wasabi, B2, and other
  S3-compatible providers.
- **Test connection** is required before the first save, and available any time.
- Deleting a destination that plans still use is refused. Deleting an unused one
  requires typing its name, and leaves its files and catalog rows in place,
  marked orphaned.

## Retention

Defined per plan × destination:

```json
{
  "mode": "gfs",
  "keep_all_days": 2,
  "daily": 7,
  "weekly": 4,
  "monthly": 12,
  "keep_last": 3
}
```

"Simple" mode (`{"mode":"simple","days":7,"keep_last":3}`) is a preset of the
same algorithm: `keep_all_days = days`, all GFS buckets 0.

**Algorithm.** Applied per database. Take that database's non-deleted backups
for this plan and destination, newest first. A backup is kept when any of the
following holds:

1. it is one of the newest `keep_last`;
2. it is younger than `keep_all_days`;
3. it is the newest backup of its calendar day, and that day is one of the
   newest `daily` distinct days that have a backup;
4. the same for ISO weeks with `weekly`, and for calendar months with
   `monthly`;
5. it is marked `keep_forever`.

Everything else is deleted. Days, weeks, and months are computed in the plan's
timezone.

**Safety rules (always on).**

- Retention runs only right after a successful delivery to that destination.
- It deletes only objects listed in the catalog for that plan. Files it does not
  know about are never touched.
- The newest successful backup of each database is never deleted, whatever the
  settings.
- Saving a retention change shows a preview first: "N backups will be deleted",
  with the list. Saving does not delete anything; the next successful run
  applies the rule.

**Legacy import.** The button scans the local destination for files matching
the current naming pattern (`<base>_YYYYMMDD_HHMMSS.fbk.gz`), shows the list,
and on confirmation adds them to the catalog under a chosen plan, marked
`imported`. From then on retention applies to them.

## Restore verification

- Per plan: `off`, `every` (after every backup), or `weekly` (default; the
  plan's newest backup, Sunday 04:00 in the plan's timezone, schedule
  editable).
- A verification is a job in the same queue. It takes the backup from the first
  local destination if there is one, otherwise downloads it from S3 to staging,
  then runs:
  ```
  gbak -c -user <u> -password <p> <staging>/verify_<id>.fbk <staging>/verify_<id>.fdb
  ```
  and deletes both files.
- The result is stored on the backup (`verified_at`, `verify_status`) and shown
  as a badge. A failure raises `verify.failed`.

## Webhook alerts

### Events

| Event | Default | When |
|---|---|---|
| `job.failed` | on | nothing reached any destination |
| `job.partial` | on | some items or destinations failed |
| `job.succeeded` | off | everything succeeded |
| `job.recovered` | on | first success for a plan/database after a failure |
| `schedule.missed` | on | a fire time passed with no run (too old for catch-up) |
| `backup.stale` | on | a database in an enabled plan has no successful backup for more than X hours (default 2 × the plan's interval, minimum 26 h), checked every 15 min |
| `disk.low` | on | free space on staging or a local destination is below a threshold (default 10 %) |
| `verify.failed` | on | restore verification failed |
| `retention.deleted` | off | summary of deleted backups |

### Delivery

- **Generic JSON:** `POST` with this body, header
  `X-Fbbackup-Signature: sha256=<hex HMAC of the body>`, and
  `X-Fbbackup-Event`.
  ```json
  {
    "event": "job.failed",
    "time": "2026-12-22T02:00:41+07:00",
    "server": "<hostname setting>",
    "plan": "daily",
    "job_id": "…",
    "databases": [{"name": "mydb.fdb", "status": "failed", "error": "…"}],
    "url": "<UI link to the job, if a base URL is configured>"
  }
  ```
- **Telegram:** bot token (encrypted) and chat id, `sendMessage` with short
  HTML-formatted text in the chosen language (English or Indonesian).
- **Slack, Discord, Google Chat:** incoming webhook URL (encrypted), plain-text
  message in their native format.
- Each webhook has an event filter and an optional plan filter.
- Retry: 3 attempts (10 s, 1 min, 5 min). Every attempt is stored in
  `webhook_deliveries` and shown in the UI.
- Dedup: the same event for the same plan and database is not sent again
  within a cooldown (default 60 min), except when the state changes
  (failed → recovered).
- A "Send test" button sends a sample event.

## Authentication and security

- **Login:** form → session cookie (`HttpOnly`, `SameSite=Lax`, `Secure` behind
  HTTPS, 24 h), as today. Sessions are kept in SQLite, so a restart does not log
  the admin out.
- **CSRF:** the `Origin`/`Host` check stays for cookie-authenticated
  state-changing requests, plus a per-session CSRF token sent by htmx in a header.
- **API tokens:** created in the UI with a name. Shown once, stored as SHA-256,
  revocable, with last-used time. `Authorization: Bearer`. The legacy
  `BACKUP_API_TOKEN` is still accepted. HTTP Basic auth stays for the API.
- **Rate limit:** 5 failed logins per IP per 15 min → locked for 15 min.
- **Audit log:** every change to plans, destinations, webhooks, settings, and
  tokens, plus every download, deletion, manual run, import, and login (success
  and failure).
- **Type-to-confirm** for deleting a plan, a destination, or a backup, and for
  importing a configuration.
- Constant-time comparisons. An empty password never authenticates.
- Secrets: AES-256-GCM with a random nonce per value. Never sent to the browser
  (forms show `••••••` and a "replace" field). Never written to logs or exports.
- File names and keys from requests are only ever looked up in the catalog,
  never joined into paths directly.
- Access is assumed to be over VPN. TLS is terminated by a reverse proxy.

## Web UI

Go `html/template` + htmx + Alpine.js, vendored and embedded with `go:embed`.
English. Pages:

- **Dashboard:** queue and running job (live log), per-database health (last
  success, stale badge), the next scheduled runs, recent alerts, disk usage.
- **Databases:** discovery list (see Database discovery); "Back up now"
  (choose destinations).
- **Plans:** list and edit: databases (checkbox list or "all"), cron with
  presets and next-5 preview, timezone, destinations, retention per destination
  with preview, verification, catch-up window, timeout. "Run now".
- **Jobs:** history with filters, details per database and destination, full
  log, cancel.
- **Backups:** catalog filtered by database, plan, and destination. Download,
  delete, keep forever, verification badge, "copy restore command".
- **Destinations:** list, add and edit, test connection, usage.
- **Alerts:** webhooks (add, edit, test), delivery history.
- **Settings:** timezone, staging folder, disk factor, history retention, alert
  language, server name, base URL, API tokens, export/import configuration,
  legacy import.
- **Audit log.**

The "copy restore command" button produces, for example:
```
gunzip -c mydb_20261222_020000.fbk.gz > /tmp/mydb.fbk
gbak -c -user SYSDBA -password '<password>' /tmp/mydb.fbk /firebird/data/mydb_restored.fdb
```

## JSON API

All under `/api/v1`, authenticated with a session, a token, or Basic auth.
`/api/v1/health` is public and returns only `{"status":"ok"}`.

| Method and path | Purpose |
|---|---|
| `GET /databases` | discovered databases with status |
| `GET/POST /plans`, `GET/PUT/DELETE /plans/{id}` | plans |
| `POST /plans/{id}/run` | enqueue a run → `202 {job_id}` |
| `POST /plans/{id}/retention-preview` | preview for a proposed retention |
| `POST /backups/run` | ad hoc backup `{databases, destinations}` → `202` |
| `GET /jobs`, `GET /jobs/{id}` | history and details |
| `GET /jobs/{id}/log` | log; `Accept: text/event-stream` for live |
| `POST /jobs/{id}/cancel` | cancel |
| `GET /backups` | catalog with filters |
| `GET /backups/{id}/download` | local stream, or `302` to an S3 presigned URL (15 min) |
| `PATCH /backups/{id}` | `keep_forever` |
| `DELETE /backups/{id}` | delete from the destination and mark deleted |
| `POST /backups/{id}/verify` | enqueue a verification |
| `GET/POST /destinations`, `PUT/DELETE /destinations/{id}`, `POST /destinations/{id}/test` | destinations |
| `GET/POST /webhooks`, `PUT/DELETE /webhooks/{id}`, `POST /webhooks/{id}/test`, `GET /webhooks/{id}/deliveries` | alerts |
| `GET/PUT /settings` | settings |
| `GET /config/export`, `POST /config/import` | configuration, without secrets |
| `POST /import-legacy` (`dry_run=true` for the list) | legacy import |
| `GET /audit` | audit log |

The current `/api/*` endpoints of `admin-api` are not kept. Breaking change,
noted in the release notes.

## CLI

```
fbbackup serve                        # what the wrapper starts
fbbackup run --plan <name|id>         # enqueue and wait, exit code reflects the result
fbbackup run --db mydb.fdb [--dest <name>]
fbbackup list [--db mydb.fdb]         # catalog
fbbackup jobs [--limit 20]
fbbackup verify --backup <id>
fbbackup export > config.json
```

Exit codes: 0 succeeded, 1 failed, 2 partial, 75 skipped or locked.

## Housekeeping

A daily job, not in the backup queue:

- deletes job logs, job rows, webhook deliveries, and audit rows older than the
  history setting (default 90 days);
- never touches `backups` rows that are not deleted;
- removes leftover staging folders of jobs that are no longer running;
- runs `PRAGMA optimize` and a WAL checkpoint.

## Migration from the bash version

On first start with no `fbbackup.db`:

1. Create the local destination "local" at `/firebird/backups`, with no prefix
   (legacy layout).
2. Create plan "default" from the env: `BACKUP_CRON` (default `0 2 * * *`),
   `BACKUP_DATABASES` (empty → `*`), timezone from `TZ`, retention
   `simple` with `days = BACKUP_RETENTION_DAYS` (default 7) and `keep_last = 3`,
   verification `weekly`.
3. Do not import existing `.fbk.gz` files. The dashboard shows "N legacy backups
   found — import?" until imported or dismissed.
4. Log a warning for each legacy env var that is set, saying it was used once as
   a seed and is now ignored.

Release:

- tag the last bash version (`v1.x`) in git and the image registry before
  merging;
- rolling back to `v1.x` keeps working: the files in `/firebird/backups` have the
  same names and format. `/firebird/backup-admin` is simply ignored;
- README: new env table, UI walkthrough, S3 and Telegram setup, restore from S3,
  `stop_grace_period`.

## Testing

- **Unit:** GFS retention (table-driven, including DST and timezone edges, ISO
  week 53, month boundaries); catch-up with a fake clock; cron next-5 preview;
  `SYSDBA.password` parsing (plain and `%q` forms); AES-GCM round trip and
  wrong-key failure; HMAC signature; dedup and "recovered" logic; path
  validation; job status derivation (succeeded/partial/failed).
- **Integration (CI, GitHub Actions):** the built image + a MinIO service
  container. Create a test database, then:
  - run a plan to local + S3;
  - check both copies and their checksums;
  - run retention with a fake clock;
  - verify a restore;
  - cancel a long job;
  - check an S3 outage gives `partial`;
  - check a webhook receiver gets a signed payload;
  - restart the container and check catch-up.
- **Shutdown:** `docker stop` during a running gbak leaves no staging files and
  a `cancelled` job, and Firebird stops cleanly (the existing wrapper check).
- `tests/backup_test.sh` is retired with `backup.sh`. Scenarios still relevant
  (lock, database name collisions such as `db` vs `db_x`, retention only after
  success) move to Go tests.

## Acceptance checks

1. With no env except an admin password, the container starts, discovers the
   databases, and the default plan runs at 02:00 in `TZ`.
2. A plan with local + S3 destinations produces one gbak run per database and
   an identical `.fbk.gz` (same SHA-256) in both places.
3. With S3 unreachable, the job ends `partial`, the local copy exists, and
   Telegram receives `job.partial`.
4. Saving a GFS rule shows the exact files the next run will delete. After the
   run, exactly those are gone, and files not in the catalog are untouched.
5. The newest successful backup of a database is never deleted by retention.
6. Stopping the container across 02:00 and starting at 05:00 runs one catch-up
   job. Starting two days later raises `schedule.missed` and runs nothing.
7. Two plans firing together run one after the other. A plan firing while
   already queued is recorded as `skipped`.
8. Weekly verification restores a backup to staging, marks it verified, and
   leaves no `.fdb` behind.
9. S3 and webhook secrets never appear in HTTP responses, exports, or logs.
   Without `BACKUP_SECRET_KEY`, saving an S3 destination is refused with a clear
   message.
10. A database file removed from `/firebird/data` makes its plan raise
    `job.partial` or `job.failed` and, after the threshold, `backup.stale`.
11. Upgrading a v1 volume seeds the default plan from env and leaves existing
    backups untouched until "import" is confirmed. Rolling back to v1 still
    finds them.
12. `docker exec … fbbackup run --plan default` works with the server up and
    with it down, never running two gbak at once.

## Open questions

- Default for `backup.stale`: is "2 × interval, minimum 26 h" right for every
  plan, or should it be set per plan in the UI?
- Should the staging folder default move outside `/firebird` (for example a
  separate volume) for databases close to the disk size?
- Alert language: one global setting, or per webhook (as written above)?
