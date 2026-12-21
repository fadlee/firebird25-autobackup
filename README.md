# Auto-backup wrapper for jacobalberty/firebird:v2.5.9-ss

This is **not** a new Firebird image — it just layers cron + `gbak` backups on
top of the `jacobalberty/firebird:v2.5.9-ss` image you already use. All the
original image's behavior (SYSDBA setup, auto-create database, auto-restore
from `/firebird/restore`, etc.) works exactly as before — the original
entrypoint is untouched, only wrapped.

## Contents

- `Dockerfile` — `FROM jacobalberty/firebird:v2.5.9-ss`, adds `cron` + `gzip`.
- `docker-entrypoint-wrapper.sh` — installs the cron schedule first, then
  `exec`s into `/usr/local/firebird/docker-entrypoint.sh` (the image's
  original entrypoint).
- `backup.sh` — runs `gbak -b` (logical/hot backup) using the same SYSDBA
  credentials the original image generates/sets
  (`/firebird/etc/SYSDBA.password`), gzips the output, rotates old backups.
- `docker-compose.yml` — usage example.

## Usage

```bash
docker compose up -d --build
```

All the env vars you normally use with the jacobalberty image
(`ISC_PASSWORD`, `FIREBIRD_DATABASE`, `FIREBIRD_USER`, `TZ`, etc.) keep
working unchanged. Only these 3 are new:

| Variable | Default | Description |
|---|---|---|
| `BACKUP_CRON` | `0 2 * * *` | Cron schedule for backups. |
| `BACKUP_RETENTION_DAYS` | `7` | Backups older than this many days are deleted automatically, per database and only after that database's backup succeeds: a database whose backups keep failing keeps its old backups. Backups of a database that no longer exists are never rotated; delete them by hand. |
| `BACKUP_DATABASES` | (empty = auto) | Comma-separated database files (`.fdb` or `.BJDB`) to back up. Empty = auto-discover all `*.fdb` and `*.BJDB` in `/firebird/data`. |
| `BACKUP_USER` | `SYSDBA` | Firebird user used by `gbak`. |
| `BACKUP_ROLE` | `RDB$ADMIN` | Firebird role passed to `gbak`; grant it to `BACKUP_USER` on each database. |
| `BACKUP_PASSWORD` | (empty = auto) | Password for `BACKUP_USER`. Empty = use `ISC_PASSWD`/`ISC_PASSWORD` from `/firebird/etc/SYSDBA.password`. |
| `BACKUP_API_ENABLED` | `false` | Set `true` to enable the embedded Web UI & Admin API. |
| `BACKUP_API_PORT` | `8080` | Port for the Web UI & API inside the container. |
| `BACKUP_API_USER` | `admin` | Username for Web UI login. |
| `BACKUP_API_PASSWORD` | (empty) | Password for Web UI login. (Either password or token is required when API is enabled). |
| `BACKUP_API_TOKEN` | (empty) | Bearer token for CLI/REST API clients. |
| `BACKUP_API_MAX_LOG_BYTES` | `65536` | Max bytes returned by `GET /api/logs` (default 64KB). |
### Grant backup role with `isql`

`BACKUP_USER` must have the `RDB$ADMIN` role on every database being backed up.
This is a SQL grant stored in the target `.fdb`/`.BJDB` database, so use the
Firebird `isql` binary—not `gsec`—to grant it. Run this once per database using
`SYSDBA` or the database owner.

For Docker Swarm, first find the running container:

```bash
CID=$(docker ps -q \
  --filter label=com.docker.swarm.service.name=dev_firebird \
  | head -1)
echo "$CID"
```

Open a shell and load the generated SYSDBA credentials:

```bash
docker exec -it "$CID" bash
source /firebird/etc/SYSDBA.password
/usr/local/firebird/bin/isql \
  /firebird/data/mydb.BJDB \
  -user "$ISC_USER" \
  -password "$ISC_PASSWD"
```

At the `SQL>` prompt, grant the role and commit it:

```sql
GRANT RDB$ADMIN TO <backup-user>;
COMMIT;
QUIT;
```

Replace `mydb.BJDB` and `<backup-user>` with the actual values. If
`SYSDBA.password` contains an old password, replace `$ISC_USER` and
`$ISC_PASSWD` with known-valid SYSDBA credentials. Verify the grant by running
`SHOW GRANTS;` in `isql` before `QUIT`. On Firebird 2.5, if `SHOW GRANTS`
is not supported by the client, the successful `GRANT` followed by `COMMIT` is
sufficient.

Set `BACKUP_USER` and its password securely through your deployment environment
or secret manager (do not commit the password to this repository):

```env
BACKUP_USER=<backup-user>
BACKUP_PASSWORD=<backup-password>
BACKUP_ROLE=RDB$ADMIN
BACKUP_DATABASES=mydb.fdb
```

The role grant is stored in the target database file, not in `security2.fdb`.
`security2.fdb` stores the user and password. `RDB$ADMIN` is an administrative
role, so a dedicated backup user is recommended instead of an application user.

## Volume

Still a single `/firebird` volume, like the original image — backups go into
the new `/firebird/backups` subfolder, no extra volume needed.

## Web Admin UI & API

Starting in `v1.3.0`, a lightweight Go-based Web UI & API is embedded directly in the container (disabled by default).

To enable:
1. Expose port `8080:8080` in `docker-compose.yml` (or your port of choice).
2. Set `BACKUP_API_ENABLED=true` and provide `BACKUP_API_PASSWORD` (and optionally `BACKUP_API_USER`).

### Web UI
Access `http://localhost:8080/` (or `/ui`) in your browser:
- Log in using your configured `BACKUP_API_USER` and `BACKUP_API_PASSWORD`.
- Once logged in, session cookies are used automatically (no manual token needed to trigger backups or download files).
- View real-time backup status and running indicators.
- Trigger manual backups on-demand with one click.
- List all backup files with direct **Download** links.
- View and refresh live backup logs.

### REST API Endpoints
- `GET /api/health` — Health check endpoint.
- `GET /api/status` — Operational status & last backup details.
- `GET /api/backups` — List all backup files.
- `GET /api/backups/{filename}` — Download a specific backup file.
- `GET /api/logs` — Tail latest execution logs.
- `POST /api/backup` — Trigger asynchronous backup (`Authorization: Bearer <TOKEN>`). Optional body `{"database":"mydb.fdb"}` backs up only that database.
- `GET /api/backup/{job_id}` — Get progress/result of a backup job: `queued`, `running`, `success`, `failed`, or `skipped` (a cron backup held the lock).

Security notes:
- With only `BACKUP_API_TOKEN` set, password login is disabled; an empty password never authenticates.
- Cookie-authenticated `POST`/`DELETE` requests must come from the UI's own origin.
- Unauthenticated `GET /api/status` omits backup file names (they reveal database names).
- Serve the UI behind TLS; the session cookie is marked `Secure` when the request is HTTPS or carries `X-Forwarded-Proto: https`.

## Manual backup / check status (CLI)

```bash
docker exec firebird25 /usr/local/bin/backup.sh
docker exec firebird25 tail -f /var/log/firebird-backup.log
```

*(Note: Cron and API triggers share an exclusive `flock` lock, preventing duplicate simultaneous backups).*
## Restore

Backup files are logical Firebird backups. Restore them with `gbak -c`.
Do not restore directly over the live database. Always restore to a new path
first, verify it, and keep the original database untouched.

### Find the container and credentials

For Docker Swarm:

```bash
CID=$(docker ps -q \
  --filter label=com.docker.swarm.service.name=dev_firebird \
  | head -1)
echo "$CID"
```

The backup credentials are available inside the container:

```bash
docker exec "$CID" bash -lc '
source /etc/firebird-backup.env
printf "user=%s role=%s password=%s\n" \
  "${BACKUP_USER:-sysdba}" \
  "${BACKUP_ROLE:-RDB\$ADMIN}" \
  "$([ -n "${BACKUP_PASSWORD:-}" ] && echo configured || echo from-SYSDBA.password)"
'
```

Do not print the actual password in logs or commit it to the repository.
`BACKUP_PASSWORD` takes precedence; otherwise use `ISC_PASSWD` from
`/firebird/etc/SYSDBA.password`.

### Automatic restore on container start

The upstream entrypoint automatically restores `.fbk` files found in
`/firebird/restore` when the corresponding `.fdb` file does not exist. It does
not overwrite an existing database.

```bash
docker exec "$CID" bash -lc '
set -e
BACKUP=$(ls -t /firebird/backups/*.fbk.gz | head -1)
gzip -dc "$BACKUP" > /tmp/restore.fbk
mkdir -p /firebird/restore
cp /tmp/restore.fbk /firebird/restore/
rm -f /tmp/restore.fbk
'

docker service update --force dev_firebird
```

Only use automatic restore when the target database file does not exist. Never
use it to overwrite a live database.

### Manual restore to a new database file

This is the safe method for testing because it never touches `/firebird/data`:

```bash
docker exec "$CID" bash -lc '
set -e
source /etc/firebird-backup.env
source /firebird/etc/SYSDBA.password
USER="${BACKUP_USER:-${ISC_USER:-sysdba}}"
PASSWORD="${BACKUP_PASSWORD:-${ISC_PASSWD:-${ISC_PASSWORD:-}}}"
BACKUP=$(ls -t /firebird/backups/*.fbk.gz | head -1)
gzip -dc "$BACKUP" > /tmp/verify.fbk
/usr/local/firebird/bin/gbak -c \
  -user "$USER" -password "$PASSWORD" -role '\''RDB$ADMIN'\'' \
  /tmp/verify.fbk /tmp/verify.fdb
'
```

The restored database is `/tmp/verify.fdb`, not the production database. Query
it for verification:

```bash
docker exec "$CID" bash -lc '
set -e
source /etc/firebird-backup.env
source /firebird/etc/SYSDBA.password
USER="${BACKUP_USER:-${ISC_USER:-sysdba}}"
PASSWORD="${BACKUP_PASSWORD:-${ISC_PASSWD:-${ISC_PASSWORD:-}}}"
printf "show database;\nshow tables;\nquit;\n" | \
  /usr/local/firebird/bin/isql /tmp/verify.fdb \
  -user "$USER" -password "$PASSWORD" -role '\''RDB$ADMIN'\''
'
```

Run application-specific queries in the same way, replacing the placeholder
with your own schema:

```bash
docker exec "$CID" bash -lc '
source /etc/firebird-backup.env
source /firebird/etc/SYSDBA.password
USER="${BACKUP_USER:-${ISC_USER:-sysdba}}"
PASSWORD="${BACKUP_PASSWORD:-${ISC_PASSWD:-${ISC_PASSWORD:-}}}"
printf "select first 5 * from MY_TABLE;\nquit;\n" | \
  /usr/local/firebird/bin/isql /tmp/verify.fdb \
  -user "$USER" -password "$PASSWORD" -role '\''RDB$ADMIN'\''
'
```

Delete the temporary files when finished:

```bash
docker exec "$CID" rm -f /tmp/verify.fbk /tmp/verify.fdb
```

### Manual restore to production

Only do this during a maintenance window. Stop the application using the
database, copy the current database first, and restore to a new filename.
Validate the restored database before changing the application connection path.
Do not use `-r overwrite` on a live database.

## Notes

- Backup uses `gbak -b` (logical backup) — safe to run while the server is
  online, no shutdown or database lock needed.
- If you later need incremental backup (`nbackup`) for large databases, just
  ask and I'll add a variant.
- `docker stop` shuts Firebird down cleanly (the wrapper stops `fbguard` and
  waits for `fbserver`). Docker waits 10 seconds by default; the compose file
  sets `stop_grace_period: 60s` for larger databases.
- Make sure the `/firebird` volume (including the `backups` subfolder) is also
  backed up at the infrastructure level (VPS snapshots, etc.) — this protects
  against database corruption, not against losing the whole volume/disk.
