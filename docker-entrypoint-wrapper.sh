#!/bin/bash
# PID 1 of the container: starts fbbackup (restarting it if it exits), starts
# Firebird through the upstream entrypoint, and shuts both down cleanly.
set -euo pipefail

FBBACKUP_BIN="${FBBACKUP_BIN:-/usr/local/bin/fbbackup}"

log() { echo "[backup-wrapper] $(date '+%Y-%m-%d %H:%M:%S') $*"; }

SUPERVISOR_PID=""
FB_PID=""
STOPPING=0

# Keeps "fbbackup serve" running, with a backoff from 1 s to 60 s. SIGTERM is
# forwarded to fbbackup, which cancels a running gbak and exits within 10 s.
supervise() {
    local delay=1 child="" stop=0 status started
    trap 'stop=1; [ -n "$child" ] && kill -TERM "$child" 2>/dev/null || true' TERM
    trap '' INT
    while [ "$stop" = 0 ]; do
        started=$SECONDS
        "$FBBACKUP_BIN" serve &
        child=$!
        # wait returns early when the trap runs; wait again until it is gone.
        while true; do
            if wait "$child"; then status=0; else status=$?; fi
            kill -0 "$child" 2>/dev/null || break
        done
        child=""
        [ "$stop" = 0 ] || break
        if (( SECONDS - started > 60 )); then delay=1; fi
        log "fbbackup exited with status ${status}; restarting in ${delay}s"
        sleep "$delay" &
        wait $! || true
        delay=$(( delay * 2 > 60 ? 60 : delay * 2 ))
    done
}

stop_supervisor() {
    if [ -n "$SUPERVISOR_PID" ]; then
        kill -TERM "$SUPERVISOR_PID" 2>/dev/null || true
        wait "$SUPERVISOR_PID" 2>/dev/null || true
        SUPERVISOR_PID=""
    fi
}

# The upstream entrypoint runs fbguard as an ordinary child (no exec) and traps
# nothing, so SIGTERM sent to it never reaches Firebird. This wrapper stops
# fbbackup first, then fbguard, which shuts fbserver down cleanly.
_term() {
    log "Termination signal received, stopping fbbackup and Firebird..."
    STOPPING=1
    stop_supervisor
    if [ -n "$FB_PID" ]; then
        kill -TERM "$FB_PID" 2>/dev/null || true
    fi
    pkill -TERM -x fbguard 2>/dev/null || true
}
trap _term SIGTERM SIGINT

# A legacy volume may contain only security2.fdb. The upstream entrypoint then
# skips initialisation although config and password are missing.
if [ -f /firebird/system/security2.fdb ] && [ ! -f /firebird/etc/firebird.conf ]; then
    log "Incomplete Firebird volume: completing the configuration from the skeleton"
    mkdir -p /firebird/etc
    for file in /usr/local/firebird/skel/etc/*; do
        [ "$(basename "$file")" = SYSDBA.password ] || cp -n "$file" /firebird/etc/
    done
    if [ ! -f /firebird/etc/SYSDBA.password ]; then
        if [ -z "${ISC_PASSWORD:-}" ]; then
            log "FAILED: ISC_PASSWORD is required to complete a legacy volume"
            exit 1
        fi
        # %q: this file is sourced by the upstream entrypoint.
        printf 'ISC_USER=SYSDBA\nISC_PASSWD=%q\nISC_PASSWORD=%q\n' \
            "$ISC_PASSWORD" "$ISC_PASSWORD" > /firebird/etc/SYSDBA.password
        chmod 400 /firebird/etc/SYSDBA.password
    fi
fi

# A legacy volume may also hold a stale pidfile from an earlier container.
rm -f /var/run/firebird/firebird.pid

if [ "$STOPPING" = 1 ]; then
    exit 0
fi
# fbbackup waits for port 3050 before running a job, so it can start first.
supervise &
SUPERVISOR_PID=$!

# Always in the background (no exec), so this wrapper stays PID 1, receives
# SIGTERM and waits until Firebird has really stopped.
/usr/local/firebird/docker-entrypoint.sh "$@" &
FB_PID=$!

# wait is interrupted (status >128) whenever the trap runs; repeat while the
# entrypoint is alive. The if/else form keeps set -e happy.
FB_STATUS=0
while true; do
    if wait "$FB_PID"; then FB_STATUS=0; else FB_STATUS=$?; fi
    kill -0 "$FB_PID" 2>/dev/null || break
done

# fbguard/fbserver may still be running as orphans; wait up to 60 s. docker
# stop allows 10 s by default: raise it with stop_grace_period (compose) or
# docker stop -t.
for _ in $(seq 1 120); do
    pgrep -x fbserver >/dev/null || pgrep -x fbguard >/dev/null || break
    sleep 0.5
done

stop_supervisor

if [ "$STOPPING" = 1 ]; then
    log "Firebird stopped"
    exit 0
fi
exit "$FB_STATUS"
