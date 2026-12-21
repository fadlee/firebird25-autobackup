# Firebird Auto-Backup Admin API — Specification

Status: proposal

## Goal

Add a small HTTP API to the existing `firebird25-autobackup` container. The
same container continues to run Firebird, cron, and `backup.sh`; no Docker
socket, second container, database, queue, or web framework is introduced.

The API is for operational monitoring and on-demand backup only.

## Scope

### In scope

- embedded lightweight single-file HTML/JS UI (at `/` or `/ui`);
- download generated backup files (`GET /api/backups/{filename}`);
- health/status check;
- list generated backup files;
- view the latest backup log/status;
- trigger one asynchronous backup from UI or API;
- bearer-token authentication for mutating endpoints and UI actions;
- one lock shared by cron, API, and UI on-demand backup.

### Out of scope

- heavy frontend build pipelines/frameworks (UI is single static HTML/CSS/JS embedded in binary);
- SQL console;
- restore from the UI/API;
- user/password administration;
- deleting backup files through the API;
- arbitrary command execution;
- changing Firebird configuration;
- exposing `security2.fdb` or backup passwords.
## Runtime configuration

| Variable | Default | Description |
|---|---:|---|
| `BACKUP_API_ENABLED` | `false` | Set `true` to start the API. Disabled by default for backwards compatibility. |
| `BACKUP_API_PORT` | `8080` | Listen port inside the container. Bind to `127.0.0.1` or a private network where possible. |
| `BACKUP_API_TOKEN` | empty | Required for `POST /api/backup`. The API must refuse to start when the API is enabled and this is empty. |
| `BACKUP_API_MAX_LOG_BYTES` | `65536` | Maximum log bytes returned by an API response. |

The token is read from the environment at startup and must never appear in
logs, `/api/status`, `/api/backups`, or error responses. A deployment secret is
preferred over putting it directly in a compose file.

## Web UI & API

Base path: `/` (UI) and `/api` (Endpoints)

### `GET /` or `GET /ui`

Returns a clean, single-page UI embedded directly inside the Go binary (`//go:embed index.html`).
Features:
- Status dashboard (server state, last backup info, running indicator).
- Backup files table (name, size, timestamp) with direct **Download** links.
- Log viewer (live/refreshable tail of backup logs).
- **Trigger Backup** button (prompts for API token or persists token in browser `localStorage`).

### `GET /api/backups/{filename}`

Downloads a specific backup file.
- Only serves files directly located in `/firebird/backups`.
- Validates `filename` is a plain basename ending with `.fbk.gz` or `.fbk`.
- Rejects directory traversal attempts (`..`, slashes) with `400 Bad Request`.
- Non-existent files return `404 Not Found`.
- Streams file directly with `Content-Disposition: attachment; filename="..."` and `Content-Type: application/gzip` or `application/octet-stream`.
#### Text-based UI Mockup

```text
+-----------------------------------------------------------------------------------------+
|  Firebird 2.5 Auto-Backup Admin                                   [ Status: IDLE / OK ] |
+-----------------------------------------------------------------------------------------+
|  [ API Token: [ **************** ] ]  [ (o) Auto-refresh (5s) ]  [ > Trigger Backup ]   |
+-----------------------------------------------------------------------------------------+
|                                                                                         |
|  LAST BACKUP STATUS                                                                     |
|  Status     : SUCCESS (2026-08-25 18:25:16 +07:00)                                      |
|  Duration   : 25s                                                                       |
|  Files      : mydb_20260825_182451.fbk.gz                                               |
|                                                                                         |
+-----------------------------------------------------------------------------------------+
|  BACKUP FILES (/firebird/backups)                                                       |
+---------------------------------------+-------------+---------------------+-------------+
| Filename                              | Size        | Modified            | Action      |
+---------------------------------------+-------------+---------------------+-------------+
| mydb_20260825_182451.fbk.gz           | 45.2 MB     | 2026-08-25 18:25:16 | [ Download ]|
| mydb_20260824_020000.fbk.gz           | 44.8 MB     | 2026-08-24 02:00:22 | [ Download ]|
| sample_20260824_020023.fbk.gz         | 1.2 MB      | 2026-08-24 02:00:25 | [ Download ]|
+---------------------------------------+-------------+---------------------+-------------+
|                                                                                         |
|  BACKUP LOGS (/var/log/firebird-backup.log)                             [ Refresh Logs ]|
+-----------------------------------------------------------------------------------------+
| [backup] 2026-08-25 18:24:51 Backup /firebird/data/mydb.fdb -> mydb_20260825_182451.fbk |
| [backup] 2026-08-25 18:25:15 OK: mydb_20260825_182451.fbk.gz                           |
| [backup] 2026-08-25 18:25:16 Membersihkan backup lebih tua dari 7 hari                  |
| [backup] 2026-08-25 18:25:16 Semua backup selesai                                       |
+-----------------------------------------------------------------------------------------+
```
### `GET /api/health`

No authentication. Intended for a container healthcheck.

Success:

```json
{"status":"ok"}
```

This endpoint checks that the HTTP API is alive. It does not claim that the
Firebird server or the last backup is healthy.

### `GET /api/status`

No authentication. Returns operational metadata without credentials. Without
authentication, `last_backup.files` is `null`, because file names reveal
database names:

```json
{
  "status": "ok",
  "backup_running": false,
  "last_backup": {
    "status": "success",
    "started_at": "2026-08-25T18:24:51+07:00",
    "finished_at": "2026-08-25T18:25:16+07:00",
    "files": ["mydb_20260825_182451.fbk.gz"]
  }
}
```

If no backup has run since the container started, `last_backup` is `null`.
The `backup_running` state is determined directly by testing the non-blocking
exclusive lock on `/var/run/firebird-backup.lock` so it accurately reflects
backups triggered via cron or API. The status metadata may be reconstructed from
`/firebird/backups` and the backup log; it must not require a new database.

### `GET /api/backups`

No authentication. Lists only regular files directly under
`/firebird/backups`, sorted newest first. Return name, size, modification time,
and whether the file is a compressed backup (`.fbk.gz`). Never return file
contents or arbitrary paths.

### `GET /api/logs`

No authentication. Returns the tail of the backup log
(`/var/log/firebird-backup.log`), up to `BACKUP_API_MAX_LOG_BYTES` (default 64KB).

Success:

```http
200 OK
Content-Type: text/plain; charset=utf-8
```

If the log file does not exist yet, returns `200 OK` with an empty body.

### `POST /api/backup`

Requires:

```http
Authorization: Bearer <BACKUP_API_TOKEN>
```

Optional JSON body:

```json
{"database":"mydb.fdb"}
```

The body is optional because the normal `BACKUP_DATABASES` configuration is the
source of truth. If `database` is supplied, it must be a plain basename and must
match an existing regular file under `/firebird/data` with an allowed database
suffix (`.fdb` or `.BJDB`). It must never be concatenated into a shell command.

Response when accepted:

```http
202 Accepted
```

```json
{"job_id":"20260825T182451Z-abc123","status":"queued"}
```

If another backup is running:

```http
409 Conflict
```

```json
{"error":"backup already running"}
```

The API must start the existing `/usr/local/bin/backup.sh`, not duplicate its
`gbak`, retention, credentials, or filename logic. The subprocess receives a
validated temporary environment only when a one-database override is requested;
the normal invocation uses the container's configured environment.

### `GET /api/backup/{job_id}`

No authentication. Returns the in-memory job state while the container is
running:

```json
{
  "job_id":"20260825T182451Z-abc123",
  "status":"running",
  "started_at":"2026-08-25T18:24:51+07:00",
  "finished_at":null,
  "exit_code":null
}
```

Allowed states: `queued`, `running`, `success`, `failed`, `skipped`. `skipped`
means `backup.sh` exited 75 because another backup held the lock. Unknown job IDs return
`404`. In-memory job history is capped (e.g. latest 50 jobs) to prevent memory
leaks. Durable evidence remains the backup files and
`/var/log/firebird-backup.log`.

## Backup locking

`backup.sh` must acquire an exclusive lock before discovering databases or
starting `gbak`. Cron and the API therefore share exactly the same lock. The
preferred implementation is the native `flock` command:

```bash
exec 9>/var/run/firebird-backup.lock
flock -n 9 || {
    log "Backup lain sedang berjalan, skip"
    exit 75
}
```

The lock must be held until all databases and retention cleanup finish. The API
maps a lock failure seen before starting the job to `409`; a lock lost between
that check and the script start ends the job as `skipped`. Cron logs the skip
and continues normally.

## Process and container model

The image remains one container, but it has two long-lived processes:

```text
PID 1  minimal shell supervisor (wrapper)
 ├─ cron
 ├─ admin-api (only when BACKUP_API_ENABLED=true)
 └─ upstream Firebird entrypoint → fbguard → fbserver
```

The wrapper must:

1. write the cron/API configuration;
2. start cron;
3. start `admin-api` only when enabled;
4. start the upstream Firebird entrypoint;
5. forward `TERM`/`INT` to API and Firebird;
6. stop the API when Firebird exits and return Firebird's exit code.

The API is disabled by default so current users keep the existing startup
behaviour. The API should listen on `0.0.0.0:$BACKUP_API_PORT` only when the
operator explicitly publishes or privately networks that port.

## Container/build changes

- Add a small Go program using only `net/http`, `encoding/json`, `os/exec`,
  `os`, `path/filepath`, `sync`, and the standard library.
- Use a multi-stage Docker build and copy one static `admin-api` binary into the
  Firebird image.
- Keep `backup.sh` as the only backup implementation.
- Add `flock` only if it is not already present in the base image.
- Add an optional API port to the compose example; do not publish it by default.
- Add a healthcheck for `/api/health` only when the API is enabled, or keep the
  existing Firebird healthcheck as the default.

## Security requirements

- `POST /api/backup` requires an exact bearer-token match.
- Use constant-time token comparison.
- Accept only `POST` for triggering; reject other methods with `405`.
- Limit request body size and reject malformed JSON.
- Set `Content-Type: application/json` and disable directory traversal.
- Do not log the `Authorization` header, token, `BACKUP_PASSWORD`, or command
  line containing credentials.
- Do not expose the API publicly without TLS/authentication at the proxy layer.
- Run the API as the existing container user needed to execute `backup.sh` and
  write `/firebird/backups`; do not add Docker socket access or `--privileged`.

## Mermaid: architecture

```mermaid
flowchart TD
    subgraph ClientLayer["Clients"]
        Browser["Web Browser (UI)"]
        CLI["curl / External API Client"]
    end

    subgraph Container["Single Docker Container"]
        subgraph AdminProcess["admin-api (:8080)"]
            WebUI["Embedded UI (/ & /ui)"]
            Endpoints["REST API (/api/*)"]
            Downloader["File Streamer (/api/backups/*)"]
        end

        subgraph Locking["Synchronization"]
            LockFile[("/var/run/firebird-backup.lock<br/>(flock -n 9)")]
        end

        subgraph Execution["Backup Execution"]
            CronWorker["cron daemon"]
            BackupScript["/usr/local/bin/backup.sh"]
            GbakBin["Firebird gbak"]
        end

        subgraph Storage["File Storage"]
            DataDir[("/firebird/data/*.fdb, *.BJDB")]
            BackupDir[("/firebird/backups/*.fbk.gz")]
            LogFile[("/var/log/firebird-backup.log")]
        end

        subgraph DBEngine["Firebird Engine"]
            FBServer["Firebird fbserver (3050)"]
        end
    end

    Browser -->|HTTP GET /| WebUI
    Browser -->|HTTP GET /api/backups/*| Downloader
    Downloader -->|Read stream| BackupDir
    Browser -->|HTTP POST /api/backup + Bearer| Endpoints
    CLI -->|HTTP POST /api/backup + Bearer| Endpoints
    
    Endpoints -->|Try Lock| LockFile
    CronWorker -->|Scheduled Run| BackupScript
    Endpoints -->|On-demand Exec| BackupScript
    BackupScript -->|Acquire/Release Lock| LockFile

    BackupScript --> GbakBin
    FBServer --> DataDir
    GbakBin -->|Read| DataDir
    GbakBin -->|Write .fbk + gzip| BackupDir
    BackupScript -->|Append output| LogFile
```

## Mermaid: on-demand sequence (UI & API)

```mermaid
sequenceDiagram
    autonumber
    actor User as Admin (Browser / curl)
    participant API as admin-api (:8080)
    participant Lock as firebird-backup.lock
    participant Script as backup.sh
    participant Gbak as gbak
    participant Disk as /firebird/backups
    participant Log as /var/log/firebird-backup.log

    alt Trigger Backup
        User->>API: POST /api/backup (Bearer Token)
        API->>API: Constant-time Token Validation
        API->>Lock: flock -n check (non-blocking)
        alt Lock is held (Backup already running)
            Lock-->>API: EWOULDBLOCK / Busy
            API-->>User: 409 Conflict {"error": "backup already running"}
        else Lock is free
            API-->>User: 202 Accepted {"job_id": "...", "status": "queued"}
            API->>Script: Execute backup.sh (Async Subprocess)
            Script->>Lock: Acquire exclusive lock (flock -n 9)
            Script->>Gbak: Run backup on *.fdb / *.BJDB
            Gbak->>Disk: Write .fbk & gzip to .fbk.gz
            Script->>Disk: Apply per-database retention after each successful backup
            Script->>Log: Append execution log
            Script->>Lock: Release lock on exit
            API->>API: Update in-memory job state (success/failed)
        end
    else Download Backup File
        User->>API: GET /api/backups/{filename}
        API->>API: Sanitize basename & verify .fbk.gz suffix
        API->>Disk: Open file stream
        Disk-->>API: File data
        API-->>User: 200 OK (Content-Disposition: attachment)
    end
```
## Acceptance checks

1. Existing startup works with `BACKUP_API_ENABLED` unset.
2. `BACKUP_ROLE=RDB$ADMIN` survives writing and sourcing the cron env file.
3. Cron and `POST /api/backup` cannot run two backups at once.
4. A valid token returns `202` and produces a `.fbk.gz` file.
5. An invalid/missing token returns `401` and runs nothing.
6. A second request during a backup returns `409`.
7. A database path such as `../../etc/passwd` is rejected.
8. `BACKUP_PASSWORD` and `BACKUP_API_TOKEN` never appear in responses or logs.
9. Firebird shutdown stops the API and the container exits with the Firebird
   process result.
