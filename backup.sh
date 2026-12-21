#!/bin/bash
set -euo pipefail

# Path bisa di-override lewat env FB_* (dipakai oleh test).
PREFIX="${FB_PREFIX:-/usr/local/firebird}"
DATA_DIR="${FB_DATA_DIR:-/firebird/data}"
BACKUP_DIR="${FB_BACKUP_DIR:-/firebird/backups}"
PASSWORD_FILE="${FB_PASSWORD_FILE:-/firebird/etc/SYSDBA.password}"
ENV_FILE="${FB_BACKUP_ENV_FILE:-/etc/firebird-backup.env}"
LOCK_FILE="${FB_BACKUP_LOCK_FILE:-/var/run/firebird-backup.lock}"
# Kode exit khusus saat backup lain sedang berjalan (EX_TEMPFAIL), supaya
# pemanggil (Admin API) bisa membedakannya dari backup yang gagal.
EXIT_LOCKED=75

log() { echo "[backup] $(date '+%Y-%m-%d %H:%M:%S') $*"; }

# --- Exclusive lock: cron dan API tidak bisa jalan bersamaan ------------------
exec 9>"$LOCK_FILE"
if ! flock -n 9; then
    log "Backup lain sedang berjalan, skip"
    exit "$EXIT_LOCKED"
fi
mkdir -p "$BACKUP_DIR"
# BACKUP_DATABASES dari pemanggil (mis. Admin API yang meminta satu database)
# harus menang atas nilai default di ENV_FILE yang di-source di bawah.
REQUESTED_DATABASES="${BACKUP_DATABASES:-}"
if [ -f "$ENV_FILE" ]; then
    # shellcheck source=/dev/null
    source "$ENV_FILE"
fi
if [ -n "$REQUESTED_DATABASES" ]; then
    BACKUP_DATABASES="$REQUESTED_DATABASES"
fi

# Ambil kredensial SYSDBA yang di-generate/di-set oleh entrypoint asli
# (berisi export ISC_USER dan ISC_PASSWORD)
if [ -f "$PASSWORD_FILE" ]; then
    # shellcheck source=/dev/null
    source "$PASSWORD_FILE"
else
    echo "[backup] $(date '+%Y-%m-%d %H:%M:%S') GAGAL: ${PASSWORD_FILE} tidak ditemukan, server mungkin belum selesai init"
    exit 1
fi

RETENTION_DAYS="${BACKUP_RETENTION_DAYS:-7}"
BACKUP_USER="${BACKUP_USER:-${ISC_USER:-sysdba}}"
BACKUP_ROLE="${BACKUP_ROLE:-RDB\$ADMIN}"
DB_PASSWORD="${BACKUP_PASSWORD:-${ISC_PASSWD:-${ISC_PASSWORD:-}}}"
TIMESTAMP=$(date '+%Y%m%d_%H%M%S')
# Daftar database: dari BACKUP_DATABASES (comma-separated) atau auto-discover
# semua *.fdb dan *.BJDB di /firebird/data
if [ -n "${BACKUP_DATABASES:-}" ]; then
    IFS=',' read -ra DB_LIST <<< "$BACKUP_DATABASES"
else
    DB_LIST=()
    while IFS= read -r -d '' f; do
        DB_LIST+=("$(basename "$f")")
    done < <(find "$DATA_DIR" -maxdepth 1 \( -name '*.fdb' -o -name '*.BJDB' \) -print0)
fi

if [ ${#DB_LIST[@]} -eq 0 ]; then
    log "Tidak ada database ditemukan untuk di-backup (cek BACKUP_DATABASES atau isi $DATA_DIR)"
    exit 0
fi

FAILED=0

for DB_NAME in "${DB_LIST[@]}"; do
    DB_NAME=$(echo "$DB_NAME" | xargs)
    DB_PATH="${DATA_DIR}/${DB_NAME}"
    BASE_NAME="${DB_NAME%.*}"
    OUT_FILE="${BACKUP_DIR}/${BASE_NAME}_${TIMESTAMP}.fbk"

    if [ ! -f "$DB_PATH" ]; then
        log "SKIP: $DB_PATH tidak ditemukan"
        continue
    fi

    log "Backup $DB_PATH -> $OUT_FILE"
    if [ -z "$DB_PASSWORD" ]; then
        log "GAGAL backup $DB_NAME: password untuk user $BACKUP_USER tidak ditemukan (set BACKUP_PASSWORD atau cek $PASSWORD_FILE)"
        FAILED=1
        continue
    fi
    if "${PREFIX}/bin/gbak" -b -user "$BACKUP_USER" -password "$DB_PASSWORD" -role "$BACKUP_ROLE" \
        -garbage_collect -verbose "$DB_PATH" "$OUT_FILE" \
        > "${BACKUP_DIR}/${BASE_NAME}_${TIMESTAMP}.log" 2>&1; then
        if gzip -f "$OUT_FILE"; then
            log "OK: $(basename "$OUT_FILE").gz"
            rm -f "${BACKUP_DIR}/${BASE_NAME}_${TIMESTAMP}.log"
            # Rotasi per database, dan hanya setelah backup database itu
            # berhasil: kalau backup gagal terus, backup lama tidak ikut habis.
            # Pola tanggal_jam mencegah "db" ikut menghapus milik "db_x".
            log "Membersihkan backup ${BASE_NAME} lebih tua dari ${RETENTION_DAYS} hari"
            find "$BACKUP_DIR" -maxdepth 1 \
                -name "${BASE_NAME}_[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]_[0-9][0-9][0-9][0-9][0-9][0-9].fbk.gz" \
                -mtime "+${RETENTION_DAYS}" -print -delete
        else
            log "GAGAL kompres $(basename "$OUT_FILE")"
            rm -f "$OUT_FILE" "${OUT_FILE}.gz"
            FAILED=1
        fi
    else
        # Hapus file .fbk setengah jadi agar tidak terlihat seperti backup valid.
        rm -f "$OUT_FILE"
        log "GAGAL backup $DB_NAME, lihat ${BASE_NAME}_${TIMESTAMP}.log"
        FAILED=1
    fi
done

# --- Rotasi log gbak lama ----------------------------------------------------
find "$BACKUP_DIR" -maxdepth 1 -name '*.log' -mtime "+${RETENTION_DAYS}" -print -delete

if [ "$FAILED" -eq 1 ]; then
    log "Selesai dengan beberapa kegagalan"
    exit 1
fi
log "Semua backup selesai"
