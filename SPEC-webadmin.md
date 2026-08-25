# Firebird Auto-Backup Admin API — Specification

Status: proposal

## Goal

Add a small HTTP API to the existing `firebird25-autobackup` container. The
same container continues to run Firebird, cron, and `backup.sh`; no Docker
socket, second container, database, queue, or web framework is introduced.

The API is for operational monitoring and on-demand backup only.

## Scope

### In scope

- health/status check;
- list generated backup files;
- view the latest backup log/status;
- trigger one asynchronous backup;
- bearer-token authentication for mutating endpoints;
- one lock shared by cron and on-demand backup.

### Out of scope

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

## API

Base path: `/api`

### `GET /api/health`

No authentication. Intended for a container healthcheck.

Success:

```json
{"status":"ok"}
```

This endpoint checks that the HTTP API is alive. It does not claim that the
Firebird server or the last backup is healthy.

### `GET /api/status`

No authentication. Returns operational metadata without credentials:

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
The status may be reconstructed from `/firebird/backups` and the backup log;
it must not require a new database.

### `GET /api/backups`

No authentication. Lists only regular files directly under
`/firebird/backups`, sorted newest first. Return name, size, modification time,
and whether the file is a compressed backup (`.fbk.gz`). Never return file
contents or arbitrary paths.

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

Allowed states: `queued`, `running`, `success`, `failed`. Unknown job IDs return
`404`. Job history is intentionally not persisted; durable evidence is the
backup file and `/var/log/firebird-backup.log`.

## Backup locking

`backup.sh` must acquire an exclusive lock before discovering databases or
starting `gbak`. Cron and the API therefore share exactly the same lock. The
preferred implementation is the native `flock` command:

```bash
exec 9>/var/run/firebird-backup.lock
flock -n 9 || {
    log "Backup lain sedang berjalan, skip"
    exit 1
}
```

The lock must be held until all databases and retention cleanup finish. The API
maps a lock failure to `409`; cron logs the skip and continues normally.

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
flowchart LR
    Client[Admin / curl] -->|Bearer token| API[admin-api :8080]
    API -->|validated request| Lock[(backup lock)]
    Lock --> Script[/usr/local/bin/backup.sh/]
    Cron[cron schedule] --> Lock
    Script --> Gbak[Firebird gbak]
    Gbak --> DB[/firebird/data/*.fdb or *.BJDB/]
    Script --> Backups[/firebird/backups/*.fbk.gz/]
    Script --> Log[/var/log/firebird-backup.log/]
    Firebird[fbserver] --> DB
```

## Mermaid: on-demand sequence

```mermaid
sequenceDiagram
    actor User
    participant API as admin-api
    participant Lock as backup lock
    participant Script as backup.sh
    participant Gbak as gbak
    participant Disk as /firebird/backups

    User->>API: POST /api/backup + Bearer token
    API->>API: Validate token and optional database basename
    API->>Lock: Try exclusive lock
    alt lock is busy
        Lock-->>API: unavailable
        API-->>User: 409 backup already running
    else lock acquired
        API-->>User: 202 job_id
        API->>Script: Start existing backup.sh
        Script->>Gbak: Backup configured database(s)
        Gbak->>Disk: Write .fbk
        Script->>Disk: gzip and retention cleanup
        Script-->>API: exit code and files
        API->>Lock: Release lock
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
