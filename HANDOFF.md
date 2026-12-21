# Handoff: `fbbackup` Phase 1

Ditulis 2026-12-21. Spec: [SPEC-v2.md](SPEC-v2.md) (sumber kebenaran).
Dokumentasi pengguna: [README.md](README.md).

## Status

- Phase 1 **selesai** (M1–M7) di branch `feat/fbbackup`; commit kode terakhir
  `b5d6540`.
- **Draft PR:** https://github.com/fadlee/firebird25-autobackup/pull/1. CI
  menemukan race di `Engine.Cancel` (sudah diperbaiki) dan kegagalan backup di
  image lama pada uji upgrade (test sekarang mengulang dan mencetak log `gbak`).
  Cek hasil run terbaru dengan `gh pr checks 1`.
- Branch dibuat dari `docs/spec-v2`, jadi juga membawa `962782d` (fix admin API
  lama) dan `e6f44cf` (spec), yang belum ada di `main`.
- `go vet` dan `go test -race ./...` lulus; `tests/integration.sh` lulus penuh
  (arm64, lokal).
- `HANDOFF.md` ini ikut di-commit. Hapus sebelum merge.

## Menunggu keputusan pemilik repo

1. PR masih draft; menandainya siap review atau merge diputuskan pemilik repo.
2. **Sebelum merge:** tag `v1.x` terakhir (git dan registry) dari commit bash
   yang memuat `962782d`, untuk rollback. Belum ada tag yang memuatnya
   (`v1.4.5` tidak).

## Sisa pekerjaan

Tidak ada item Phase 1 yang belum dikerjakan. Yang **belum diuji**:

- amd64 dan workflow CI yang baru (`.github/workflows/ci.yml` belum pernah jalan);
- AWS S3 asli;
- Telegram, Slack, Discord, Google Chat asli (Telegram baru ke server tiruan);
- reverse proxy dengan TLS;
- database berukuran besar;
- jadwal 02:00 sungguhan (catch-up diuji dengan restart selang menit,
  `schedule.missed` dengan clock palsu).

`.github/workflows/docker-build.yml` tidak diubah: tanpa `platforms`, jadi
rilis hanya amd64.

## Hasil acceptance checks (bagian akhir spec)

- Lulus: 1, 2, 4, 5, 6, 7, 8, 9, 11, 12.
- 3 sebagian: `job.partial` diterima webhook generic, bukan Telegram asli.
- 10 lulus hanya untuk plan yang menyebut nama database. Pada plan `*`
  (termasuk `default`), database yang dihapus keluar diam-diam tanpa alert.
  Ini sesuai definisi `*` di spec; mengubahnya perlu keputusan.

## Penyimpangan dari rencana atau perilaku lama

- Integration test memakai RustFS 1.0.4; image `minio/minio` tidak bisa
  di-pull lagi. Teks spec sudah disesuaikan.
- `go.mod` memakai Go 1.26.0 (rencana 1.25; dependensi butuh 1.26).
- UI aktif tanpa password/token berarti `fbbackup` menolak start, sehingga
  **tidak ada backup** (sesuai spec, ditulis di README bagian upgrade).
- Folder data tanpa database membuat job `failed` (dulu dianggap sukses).
- Job menunggu port 3050 stabil sebelum jalan (tambahan di luar spec).
- Verifikasi mingguan memeriksa backup terbaru tiap database.
- Type-to-confirm hanya di UI, tidak di API.
- Password Firebird berisi spasi atau `$` merusak entrypoint upstream
  (batasan lama).
- Spec menyebut retensi diuji dengan fake clock; integration test memakai
  `keep_last=1` tanpa clock palsu di binary.

## Peta kode

| Lokasi | Isi |
|---|---|
| `cmd/fbbackup/` | CLI dan `serve` |
| `internal/engine/` | antrean, pipeline backup, retensi, verify, scheduler |
| `internal/app/` | service layer yang dipakai API dan UI |
| `internal/web/` | auth, `/api/v1`, UI (`templates/`, `static/`) |
| `internal/store/` | SQLite dan migrasi |
| `internal/{dest,retention,schedule,notify,secret,fbcred,discovery,config}` | sesuai nama |
| `docker-entrypoint-wrapper.sh` | supervisi `fbbackup` + Firebird |
| `tests/integration.sh` | end-to-end: Firebird, RustFS, upgrade, rollback |

## Cara menjalankan

```bash
go test -race -count=1 ./...
docker build -t fbbackup:dev .
IMAGE=fbbackup:dev bash tests/integration.sh   # sekitar 10 menit; KEEP=1 untuk debug
docker run --rm -v "$PWD:/mnt:ro" koalaman/shellcheck:stable -S warning \
  /mnt/tests/integration.sh /mnt/docker-entrypoint-wrapper.sh
```

## Jebakan di mesin ini

- Disk host hampir penuh (sekitar 3 GiB). Saat penuh, VM Docker (`kiri`) jadi
  read-only; perbaiki dengan melegakan ruang lalu `kiri engine restart`. Cek
  `df -h /System/Volumes/Data` sebelum build.
- Image yang tersisa dan boleh dihapus: `fbbackup:dev`, `rustfs/rustfs:1.0.4`,
  `python:3-alpine`, `ghcr.io/fadlee/firebird25-autobackup:1.4.5`. Container,
  volume, dan cache proyek lain jangan disentuh.
- Jangan mengedit `tests/integration.sh` saat sedang berjalan (bash membaca
  skrip bertahap).
- Skenario S3 mati menunggu retry sekitar 3 menit; jangan dikira hang.
