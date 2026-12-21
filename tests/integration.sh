#!/usr/bin/env bash
# End-to-end test against a real Firebird 2.5 server and an S3-compatible
# server (RustFS). Needs docker, curl 7.75+ and python3.
#
#   tests/integration.sh
#
# IMAGE=<tag>      test an image that is already built (default: build one)
# OLD_IMAGE=<tag>  the v1 release used for the upgrade test
# KEEP=1           leave containers and volumes behind for inspection
set -euo pipefail

cd "$(dirname "$0")/.."

IMAGE="${IMAGE:-}"
OLD_IMAGE="${OLD_IMAGE:-ghcr.io/fadlee/firebird25-autobackup:1.4.5}"
S3_IMAGE="${S3_IMAGE:-rustfs/rustfs:1.0.4}"
PY_IMAGE="${PY_IMAGE:-python:3-alpine}"

RUN="fbbit-$$"
NET="$RUN" APP="$RUN-app" S3="$RUN-s3" HOOK="$RUN-hook" OFF="$RUN-offline" OLD="$RUN-old"
VOL="$RUN-data" UPVOL="$RUN-upgrade"

FBPW=s3cretpw
UIPW=ui-password
S3KEY=fbbtestkey
S3SECRET=fbbtestsecret123
BUCKET=fbbackup
HOOKSECRET=hook-secret
KEY=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef

BASE="" S3URL=""
ROWS=$(mktemp)

step() { printf '\n=== %s\n' "$*"; }
ok() { printf '  ok: %s\n' "$*"; }
die() {
    printf '  FAIL: %s\n' "$*" >&2
    exit 1
}

cleanup() {
    local code=$?
    rm -f "$ROWS"
    if [ "$code" -ne 0 ]; then
        echo "--- last lines of the application log ---" >&2
        docker logs "$APP" 2>&1 | tail -40 >&2 || true
    fi
    if [ -z "${KEEP:-}" ]; then
        docker rm -f "$APP" "$S3" "$HOOK" "$OFF" "$OLD" >/dev/null 2>&1 || true
        docker volume rm "$VOL" "$UPVOL" >/dev/null 2>&1 || true
        docker network rm "$NET" >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT

# --- helpers ----------------------------------------------------------------

# json EXPR: evaluate a Python expression over the JSON on stdin, named d.
json() {
    python3 -I -c 'import json,sys; d=json.load(sys.stdin); r=eval(sys.argv[1]); print(r if isinstance(r,str) else json.dumps(r))' "$1"
}

# api METHOD PATH [BODY]
api() {
    local args=(-sS --fail-with-body --max-time 120 -u "admin:$UIPW" -X "$1")
    if [ $# -gt 2 ]; then
        args+=(-H 'Content-Type: application/json' --data-binary "$3")
    fi
    curl "${args[@]}" "$BASE/api/v1$2"
}

s3curl() {
    curl -sS --fail-with-body --aws-sigv4 aws:amz:us-east-1:s3 --user "$S3KEY:$S3SECRET" \
        -H 'x-amz-content-sha256: UNSIGNED-PAYLOAD' "$@"
}

s3keys() { s3curl "$S3URL/$BUCKET?list-type=2" | grep -o '<Key>[^<]*</Key>' | sed 's/<[^>]*>//g' || true; }

hostport() { docker port "$1" "$2/tcp" | head -1; }

# waitfor SECONDS DESCRIPTION COMMAND...
waitfor() {
    local limit=$1 what=$2 start=$SECONDS
    shift 2
    until "$@" >/dev/null 2>&1; do
        [ $((SECONDS - start)) -lt "$limit" ] || die "timed out waiting for $what"
        sleep 1
    done
}

has_database() { [ "$(api GET /databases | json "any(x['name']=='$1' for x in d)")" = true ]; }

# start_app IMAGE CONTAINER VOLUME [docker run options...]
start_app() {
    local image=$1 name=$2 volume=$3
    shift 3
    docker run -d --name "$name" --network "$NET" -p 127.0.0.1::8080 -v "$volume:/firebird" \
        -e ISC_PASSWORD="$FBPW" -e FIREBIRD_DATABASE=sales.fdb -e TZ=Asia/Jakarta "$@" "$image" >/dev/null
}

# Docker picks a new host port on every start.
connect() {
    BASE="http://$(hostport "$APP" 8080)"
    waitfor 120 "the web server" curl -sf "$BASE/api/v1/health"
    waitfor 120 "sales.fdb" has_database sales.fdb
}

job_status() { api GET "/jobs/$1" | json "d['status']"; }
finished() {
    local status
    status=$(job_status "$1") || return 1
    case "$status" in queued | running) return 1 ;; esac
}

# expect_job ID STATUS [SECONDS]
expect_job() {
    waitfor "${3:-180}" "job $1" finished "$1"
    local got
    got=$(job_status "$1")
    if [ "$got" != "$2" ]; then
        api GET "/jobs/$1/log" >&2 || true
        die "job $1 is $got, want $2"
    fi
}

last_job() { api GET "/jobs?limit=1" | json "d[0]['id']"; }

run_plan() { api POST /plans/1/run | json "d['job_id']"; }

staging_files() { docker exec "$APP" sh -c 'find /firebird/backup-admin/staging -type f | wc -l' | tr -d ' '; }
gbak_writing() { [ "$(job_status "$1")" = running ] && [ "$(staging_files)" != 0 ]; }

# --- setup ------------------------------------------------------------------

if [ -z "$IMAGE" ]; then
    IMAGE=fbbackup:integration
    step "build $IMAGE"
    docker build -q -t "$IMAGE" . >/dev/null
fi

step "start RustFS, webhook receiver and fbbackup"
docker network create "$NET" >/dev/null
docker run -d --name "$S3" --network "$NET" --network-alias s3 -p 127.0.0.1::9000 \
    -e RUSTFS_ACCESS_KEY="$S3KEY" -e RUSTFS_SECRET_KEY="$S3SECRET" "$S3_IMAGE" >/dev/null

# Answers 204 and prints one line per request, with the signature checked.
RECEIVER='
import hashlib, hmac, http.server, json, os
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        want = "sha256=" + hmac.new(os.environ["KEY"].encode(), body, hashlib.sha256).hexdigest()
        valid = hmac.compare_digest(want, self.headers.get("X-Fbbackup-Signature", ""))
        print(json.dumps({"event": self.headers.get("X-Fbbackup-Event"), "valid": valid}), flush=True)
        self.send_response(204)
        self.end_headers()
    def log_message(self, *a):
        pass
http.server.ThreadingHTTPServer(("", 8000), H).serve_forever()
'
docker run -d --name "$HOOK" --network "$NET" --network-alias hook -e KEY="$HOOKSECRET" "$PY_IMAGE" python3 -c "$RECEIVER" >/dev/null

start_app "$IMAGE" "$APP" "$VOL" -e BACKUP_UI_PASSWORD="$UIPW" -e BACKUP_SECRET_KEY="$KEY"
connect

S3URL="http://$(hostport "$S3" 9000)"
waitfor 60 "RustFS" s3curl -o /dev/null "$S3URL/"
s3curl -o /dev/null -X PUT "$S3URL/$BUCKET"
ok "running"

# --- tests ------------------------------------------------------------------

step "CLI through the running server"
docker exec "$APP" fbbackup run --plan default || die "fbbackup run exited $?"
ok "run --plan default"

step "local and S3 destinations hold identical files"
S3ID=$(api POST /destinations "{\"name\":\"offsite\",\"kind\":\"s3\",\"access_key\":\"$S3KEY\",\"secret_key\":\"$S3SECRET\",
    \"config\":{\"endpoint\":\"s3:9000\",\"region\":\"us-east-1\",\"bucket\":\"$BUCKET\",\"prefix\":\"it\",\"path_style\":true}}" | json "d['id']")
api POST /webhooks "{\"name\":\"receiver\",\"kind\":\"generic\",\"url\":\"http://hook:8000/\",\"secret\":\"$HOOKSECRET\",
    \"events\":[\"job.succeeded\",\"job.partial\",\"job.failed\",\"job.recovered\"],\"plan_ids\":[],\"enabled\":true}" >/dev/null
KEEPALL='{"mode":"gfs","keep_all_days":7,"keep_last":3}'
api PUT /plans/1 "{\"destinations\":[{\"destination_id\":1,\"retention\":$KEEPALL},{\"destination_id\":$S3ID,\"retention\":$KEEPALL}]}" >/dev/null
JOB=$(run_plan)
expect_job "$JOB" succeeded

check_checksums() {
    local id dest key sum got
    api GET "/backups?database=sales.fdb" | json "'\n'.join('%d %d %s %s' % (b['id'], b['destination_id'], b['key'], b['sha256']) for b in d if b['job_id']==$JOB)" >"$ROWS"
    [ "$(wc -l <"$ROWS" | tr -d ' ')" = 2 ] || die "want one backup per destination"
    while read -r id dest key sum; do
        if [ "$dest" = 1 ]; then
            got=$(docker exec "$APP" sha256sum "/firebird/backups/$key" | cut -d' ' -f1)
        else
            got=$(s3curl "$S3URL/$BUCKET/$key" | python3 -I -c 'import hashlib,sys; print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())')
        fi
        [ "$got" = "$sum" ] || die "checksum of $key at destination $dest: $got, catalog says $sum"
        ok "destination $dest: $key"
    done <"$ROWS"
}
check_checksums

step "restore verification from both destinations"
while read -r id dest key sum; do
    expect_job "$(api POST "/backups/$id/verify" | json "d['job_id']")" succeeded
    [ "$(api GET "/backups?database=sales.fdb" | json "[b['verify_status'] for b in d if b['id']==$id][0]")" = ok ] || die "backup $id not marked verified"
    ok "destination $dest restores"
done <"$ROWS"
[ "$(staging_files)" = 0 ] || die "verification left files in staging"

step "signed webhook"
waitfor 60 "the webhook" sh -c "docker logs $HOOK 2>&1 | grep -q '\"job.succeeded\", \"valid\": true'"
[[ $(docker logs "$HOOK" 2>&1) != *'"valid": false'* ]] || die "a signature did not verify"
ok "job.succeeded with a valid signature"

step "retention deletes exactly what the preview lists"
ONE='{"mode":"gfs","keep_last":1}'
docker exec "$APP" sh -c 'echo keep me >/firebird/backups/not-in-catalog_20200101_000000.fbk.gz'
keys() { api GET "/backups?database=sales.fdb&destination_id=$1" | json "' '.join(sorted(b['key'] for b in d))"; }
preview() {
    api POST /plans/1/retention-preview "{\"destination_id\":$1,\"retention\":$ONE}" |
        json "' '.join(sorted(b['key'] for b in d['backups'] if b['database']=='sales.fdb'))"
}
LOCAL_KEYS=$(keys 1) S3_KEYS=$(keys "$S3ID") LOCAL_DEL=$(preview 1) S3_DEL=$(preview "$S3ID")
[ -n "$LOCAL_DEL" ] && [ -n "$S3_DEL" ] || die "the preview lists nothing"
api PUT /plans/1 "{\"destinations\":[{\"destination_id\":1,\"retention\":$ONE},{\"destination_id\":$S3ID,\"retention\":$ONE}]}" >/dev/null
[ "$(keys 1)" = "$LOCAL_KEYS" ] && [ "$(keys "$S3ID")" = "$S3_KEYS" ] || die "saving the rule deleted something"
expect_job "$(run_plan)" succeeded
# gone BEFORE AFTER: the keys of BEFORE that are not in AFTER.
gone() { python3 -I -c 'import sys; print(" ".join(sorted(set(sys.argv[1].split()) - set(sys.argv[2].split()))))' "$1" "$2"; }
[ "$(gone "$LOCAL_KEYS" "$(keys 1)")" = "$LOCAL_DEL" ] || die "local: deleted differs from the preview"
[ "$(gone "$S3_KEYS" "$(keys "$S3ID")")" = "$S3_DEL" ] || die "S3: deleted differs from the preview"
n=$(docker exec "$APP" sh -c 'ls /firebird/backups/sales_*.fbk.gz | wc -l' | tr -d ' ')
[ "$n" = 1 ] || die "$n local files left"
n=$(s3keys | grep -c 'sales_.*\.fbk\.gz$')
[ "$n" = 1 ] || die "$n S3 objects left"
docker exec "$APP" test -f /firebird/backups/not-in-catalog_20200101_000000.fbk.gz || die "an uncataloged file was deleted"
docker exec "$APP" rm /firebird/backups/not-in-catalog_20200101_000000.fbk.gz
ok "one backup left per destination, uncataloged file untouched"

step "S3 down gives a partial job (retries take about 3 minutes)"
docker stop "$S3" >/dev/null
code=0
docker exec "$APP" fbbackup run --plan default || code=$?
[ "$code" = 2 ] || die "exit code $code, want 2"
expect_job "$(last_job)" partial 600
waitfor 60 "the webhook" sh -c "docker logs $HOOK 2>&1 | grep -q '\"job.partial\", \"valid\": true'"
[ "$(staging_files)" = 0 ] || die "staging not empty"
docker start "$S3" >/dev/null
S3URL="http://$(hostport "$S3" 9000)"
waitfor 60 "RustFS" s3curl -o /dev/null "$S3URL/"
expect_job "$(run_plan)" succeeded
waitfor 60 "the webhook" sh -c "docker logs $HOOK 2>&1 | grep -q '\"job.recovered\", \"valid\": true'"
ok "partial, then recovered"

step "no secret in responses, exports or logs"
SEEN=$(
    for path in /destinations /webhooks /config/export /audit /settings "/jobs?limit=100"; do api GET "$path"; done
    docker logs "$APP" 2>&1
    docker exec "$APP" sh -c 'cat /firebird/backup-admin/logs/*'
)
for secret in "$S3SECRET" "$HOOKSECRET" "$KEY"; do
    [[ $SEEN != *"$secret"* ]] || die "a secret shows up: ${secret:0:4}..."
done
[[ $(api GET /config/export; docker exec "$APP" sh -c 'cat /firebird/backup-admin/logs/*') != *"$FBPW"* ]] ||
    die "the Firebird password shows up"
ok "none found"

step "catch-up after a restart"
read -r MIN HOUR EPOCH <<EOF
$(python3 -I -c 'import time; t=(int(time.time())//60+2)*60; g=time.gmtime(t); print(g.tm_min, g.tm_hour, t)')
EOF
api PUT /plans/1 "{\"cron\":\"$MIN $HOUR * * *\",\"timezone\":\"UTC\"}" >/dev/null
BEFORE=$(last_job)
docker stop "$APP" >/dev/null
sleep $((EPOCH + 70 - $(date +%s)))
docker start "$APP" >/dev/null
connect
caught_up() { [ "$(api GET /jobs | json "any(j['id']>$BEFORE and j['trigger']=='catchup' and j['kind']=='backup' for j in d)")" = true ]; }
waitfor 60 "the catch-up job" caught_up
expect_job "$(api GET /jobs | json "[j['id'] for j in d if j['id']>$BEFORE and j['trigger']=='catchup' and j['kind']=='backup'][0]")" succeeded
api PUT /plans/1 '{"cron":"0 2 * * *","timezone":""}' >/dev/null
ok "missed run executed once"

step "cancel a running job"
docker exec -i "$APP" /usr/local/firebird/bin/isql -q -user SYSDBA -password "$FBPW" <<'SQL'
CREATE DATABASE 'localhost:/firebird/data/big.fdb';
CREATE TABLE big (id INTEGER, pad VARCHAR(400));
COMMIT;
SET TERM ^ ;
EXECUTE BLOCK AS DECLARE i INTEGER = 0; BEGIN
  WHILE (i < 300000) DO BEGIN
    INSERT INTO big VALUES (:i, LPAD(:i, 400, 'abcdefgh' || :i));
    i = i + 1;
  END
END^
SET TERM ; ^
COMMIT;
SQL
run_big() { api POST /backups/run '{"databases":["big.fdb"],"destinations":[1]}' | json "d['job_id']"; }
no_big_backup() {
    [ "$(api GET "/backups?database=big.fdb" | json "len(d)")" = 0 ] || die "a backup of big.fdb was cataloged"
}
JOB=$(run_big)
waitfor 60 "gbak to write" gbak_writing "$JOB"
api POST "/jobs/$JOB/cancel" >/dev/null
expect_job "$JOB" cancelled 60
[ "$(staging_files)" = 0 ] || die "staging not empty"
no_big_backup
ok "cancelled, nothing left behind"

step "docker stop during gbak"
JOB=$(run_big)
waitfor 60 "gbak to write" gbak_writing "$JOB"
docker stop "$APP" >/dev/null
code=$(docker inspect -f '{{.State.ExitCode}}' "$APP")
[ "$code" = 0 ] || die "container exit code $code (137 = killed after the 10 s grace period)"
left=$(docker run --rm -v "$VOL:/firebird" --entrypoint sh "$IMAGE" -c \
    'find /firebird/backup-admin/staging -type f; find /firebird/backups -name "big*"')
[ -z "$left" ] || die "left behind: $left"
docker start "$APP" >/dev/null
connect
expect_job "$JOB" cancelled 10
[[ $(api GET "/jobs/$JOB" | json "d['error']") == *'shutting down'* ]] || die "unexpected job error"
no_big_backup
docker exec "$APP" rm /firebird/data/big.fdb
ok "clean shutdown within the grace period"

step "CLI without a running server"
docker stop "$APP" >/dev/null
# The same volume with Firebird up and "fbbackup serve" replaced by a no-op.
start_app "$IMAGE" "$OFF" "$VOL" -e FBBACKUP_BIN=/bin/true -e BACKUP_UI_PASSWORD="$UIPW" -e BACKUP_SECRET_KEY="$KEY"
firebird_up() {
    echo 'quit;' | docker exec -i "$OFF" /usr/local/firebird/bin/isql -q -user SYSDBA -password "$FBPW" localhost:/firebird/data/sales.fdb
}
waitfor 120 "Firebird" firebird_up
docker exec "$OFF" fbbackup run --plan default || die "offline run exited $?"
[[ $(docker exec "$OFF" fbbackup list) == *sales* ]] || die "list shows no backup"
ok "run and list"
docker rm -f "$OFF" "$APP" >/dev/null

step "upgrade from $OLD_IMAGE"
start_app "$OLD_IMAGE" "$OLD" "$UPVOL" -e BACKUP_RETENTION_DAYS=30
old_up() {
    echo 'quit;' | docker exec -i "$OLD" /usr/local/firebird/bin/isql -q -user SYSDBA -password "$FBPW" localhost:/firebird/data/sales.fdb
}
waitfor 120 "Firebird in the old image" old_up
# The v1 script runs right after Firebird first accepts a connection; retry
# while the old image finishes starting, and show gbak's log when it keeps failing.
old_backup() {
    local try
    for try in 1 2 3 4 5 6; do
        docker exec "$OLD" /usr/local/bin/backup.sh && return 0
        docker exec "$OLD" sh -c 'tail -n 20 /firebird/backups/*.log' >&2 || true
        sleep 5
    done
    die "the old image could not back up"
}
old_backup
legacy() { docker exec "$1" sh -c 'cd /firebird/backups && find . -type f -name "sales_*" | sort | xargs sha256sum'; }
BEFORE=$(legacy "$OLD")
[ -n "$BEFORE" ] || die "the old image made no backup"
docker rm -f "$OLD" >/dev/null

# BACKUP_API_PASSWORD is the v1 name and must keep working.
start_app "$IMAGE" "$APP" "$UPVOL" -e BACKUP_API_PASSWORD="$UIPW" -e BACKUP_RETENTION_DAYS=30
connect
[ "$(api GET /plans | json "[p['name'] for p in d]")" = '["default"]' ] || die "default plan not seeded"
[ "$(api GET /backups | json "len(d)")" = 0 ] || die "legacy files cataloged without being asked"
api PUT /plans/1 '{"destinations":[{"destination_id":1,"retention":{"mode":"gfs","keep_last":1}}]}' >/dev/null
sleep 1
expect_job "$(run_plan)" succeeded
AFTER=$(legacy "$APP")
while read -r line; do
    grep -qF "$line" <<<"$AFTER" || die "a legacy file changed or disappeared: $line"
done <<<"$BEFORE"
ok "legacy files untouched before import"
dry=$(api POST '/import-legacy?dry_run=true' '{"destination_id":1,"plan_id":1}' | json "len(d['files'])")
n=$(api POST /import-legacy '{"destination_id":1,"plan_id":1}' | json "d['imported']")
[ "$n" -ge 1 ] && [ "$n" = "$dry" ] || die "imported $n, preview said $dry"
ok "imported $n legacy backup(s)"

step "rollback to the old image"
docker rm -f "$APP" >/dev/null
start_app "$OLD_IMAGE" "$OLD" "$UPVOL" -e BACKUP_RETENTION_DAYS=30
waitfor 120 "Firebird in the old image" old_up
old_backup
AFTER=$(legacy "$OLD")
while read -r line; do
    grep -qF "$line" <<<"$AFTER" || die "a legacy file is gone after the rollback: $line"
done <<<"$BEFORE"
ok "the old release still finds and makes backups"

step "all integration tests passed"
