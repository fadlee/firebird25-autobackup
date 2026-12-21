#!/bin/bash
# Test untuk backup.sh memakai gbak palsu. Butuh Linux (flock dari util-linux),
# bash, gzip dan GNU find. Jalankan: bash tests/backup_test.sh
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCRIPT="$ROOT/backup.sh"
PASS=0
FAIL=0

ok()   { PASS=$((PASS + 1)); echo "ok   - $*"; }
fail() { FAIL=$((FAIL + 1)); echo "FAIL - $*"; }
check() { local desc="$1"; shift; if "$@"; then ok "$desc"; else fail "$desc"; fi; }

# Siapkan sandbox baru: data, backup, file password, env file, dan gbak palsu.
setup() {
    T="$(mktemp -d)"
    mkdir -p "$T/prefix/bin" "$T/data" "$T/backups" "$T/etc"
    export FB_PREFIX="$T/prefix" FB_DATA_DIR="$T/data" FB_BACKUP_DIR="$T/backups"
    export FB_PASSWORD_FILE="$T/etc/SYSDBA.password"
    export FB_BACKUP_ENV_FILE="$T/backup.env" FB_BACKUP_LOCK_FILE="$T/backup.lock"
    printf 'ISC_USER=SYSDBA\nISC_PASSWD=%q\n' 'p@ss word$1' > "$FB_PASSWORD_FILE"
    # Sama seperti yang ditulis docker-entrypoint-wrapper.sh (BACKUP_DATABASES kosong).
    printf 'BACKUP_RETENTION_DAYS=%q\nBACKUP_DATABASES=%q\nBACKUP_ROLE=%q\n' 7 '' 'RDB$ADMIN' > "$FB_BACKUP_ENV_FILE"
    # gbak palsu: argumen terakhir = file output, sebelumnya = database.
    # Database yang namanya mengandung "bad" menulis output setengah jadi lalu gagal.
    cat > "$T/prefix/bin/gbak" <<'EOF'
#!/bin/bash
db="${@: -2:1}"; out="${@: -1}"
echo "$*" >> "$(dirname "$out")/gbak-calls.txt"
echo "partial-or-full-backup" > "$out"
case "$db" in *bad*) echo "gbak: simulated error"; exit 1;; esac
exit 0
EOF
    chmod +x "$T/prefix/bin/gbak"
    unset BACKUP_DATABASES BACKUP_PASSWORD BACKUP_USER
}

teardown() { rm -rf "$T"; }

old_backup() { # old_backup <nama-file> -> buat file backup berumur 30 hari
    echo old | gzip > "$T/backups/$1"
    touch -d '30 days ago' "$T/backups/$1"
}

count() { find "$T/backups" -maxdepth 1 -name "$1" | wc -l | tr -d ' '; }

# 1. BACKUP_DATABASES dari pemanggil tidak boleh ditimpa ENV_FILE.
setup
touch "$T/data/one.fdb" "$T/data/two.fdb"
BACKUP_DATABASES=one.fdb bash "$SCRIPT" > "$T/out.txt" 2>&1
rc=$?
check "request satu database: exit 0" [ "$rc" -eq 0 ]
check "request satu database: one.fdb di-backup" [ "$(count 'one_*.fbk.gz')" = 1 ]
check "request satu database: two.fdb tidak di-backup" [ "$(count 'two_*.fbk.gz')" = 0 ]
teardown

# 2. Tanpa permintaan khusus: semua database di-backup, password ber-spasi terbaca.
setup
touch "$T/data/one.fdb" "$T/data/two.fdb"
bash "$SCRIPT" > "$T/out.txt" 2>&1
rc=$?
check "auto-discover: exit 0" [ "$rc" -eq 0 ]
check "auto-discover: dua database di-backup" [ "$(count '*.fbk.gz')" = 2 ]
check "password dengan spasi dan \$ diteruskan utuh" grep -q -- '-password p@ss word$1 ' "$T/backups/gbak-calls.txt"
teardown

# 3. Backup gagal: tidak ada .fbk setengah jadi, backup lama database itu aman.
setup
touch "$T/data/bad.fdb"
old_backup "bad_20200101_000000.fbk.gz"
bash "$SCRIPT" > "$T/out.txt" 2>&1
rc=$?
check "backup gagal: exit 1" [ "$rc" -eq 1 ]
check "backup gagal: tidak meninggalkan file .fbk" [ "$(count '*.fbk')" = 0 ]
check "backup gagal: log gbak disimpan" [ "$(count 'bad_*.log')" = 1 ]
check "backup gagal: backup lama tidak dirotasi" [ -f "$T/backups/bad_20200101_000000.fbk.gz" ]
teardown

# 4. Rotasi per database: hanya backup lama milik database yang sukses dihapus,
#    dan prefix "db" tidak ikut menghapus milik "db_x".
setup
touch "$T/data/db.fdb" "$T/data/db_x.fdb"
old_backup "db_20200101_000000.fbk.gz"
old_backup "db_x_20200101_000000.fbk.gz"
BACKUP_DATABASES=db.fdb bash "$SCRIPT" > "$T/out.txt" 2>&1
check "rotasi: backup lama db.fdb dihapus" [ ! -f "$T/backups/db_20200101_000000.fbk.gz" ]
check "rotasi: backup lama db_x tidak tersentuh" [ -f "$T/backups/db_x_20200101_000000.fbk.gz" ]
check "rotasi: backup baru db.fdb ada" [ "$(count 'db_2*.fbk.gz')" = 1 ]
teardown

# 5. Lock sedang dipegang: exit 75 (bukan 1) dan tidak menjalankan gbak.
setup
touch "$T/data/one.fdb"
exec 8>"$FB_BACKUP_LOCK_FILE"
flock -n 8
bash "$SCRIPT" > "$T/out.txt" 2>&1
rc=$?
exec 8>&-
check "lock dipegang: exit 75" [ "$rc" -eq 75 ]
check "lock dipegang: gbak tidak dipanggil" [ ! -f "$T/backups/gbak-calls.txt" ]
teardown

echo "---"
echo "pass=$PASS fail=$FAIL"
[ "$FAIL" -eq 0 ]
