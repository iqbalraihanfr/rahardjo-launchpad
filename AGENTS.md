# AGENTS.md — Rahardjo Launchpad (`intern-sumopod`)

Proyek ini terdaftar di vault Knowledge pada `projects/intern-sumopod/index.md`.
Handoff kanonis repo ada di [docs/HANDOFF.md](docs/HANDOFF.md).

## Mulai sesi

1. Baca [docs/HANDOFF.md](docs/HANDOFF.md) terlebih dahulu.
2. Pada vault Knowledge, baca `projects/intern-sumopod/index.md`, `decisions.md`, dan maksimal 5 entri terbaru dari `log.md`.
3. Ikuti alur QA lintas proyek (`wiki/alur-qa-lintas-proyek.md#Proyek kode`). Perubahan pada ledger/saldo, webhook pembayaran, isolasi auth/tenant, dan eksekusi container termasuk kategori risiko **T2**.

## Aturan proyek

- **Jalur produk saja:** jangan pernah menguji, memindai, atau mencari celah keamanan pada situs maupun layanan produksi `sumopod.com`. Audit keamanan hanya dilakukan terhadap kode di repo ini.
- **Isolasi produksi (Opsi B):** demo publik di `https://launchpad.rahardjo.dev` **hanya** menjalankan web app Go stateless + Postgres terisolasi dengan batasan resource ketat. **Dilarang keras** me-mount `/var/run/docker.sock`, mengaktifkan `LAUNCHPAD_LOCAL_DOCKER=1` di produksi, atau menjalankan container runner eksperimental di VPS produksi. Eksekusi Docker hardened dijalankan hanya di environment lokal/terisolasi.
- **Tanpa biaya & kredensial produksi:** jangan memakai uang nyata, kredensial pembayaran produksi, atau API AI berbayar tanpa persetujuan eksplisit pemilik.
- **Komunikasi eksternal:** jangan mengirim email, CV, atau update progres kepada pihak eksternal sebelum direview dan disetujui pemilik.
- **Repo aman publik:** jangan pernah menyimpan secret, token, data pribadi/kontak privat, atau path lokal pribadi di berkas yang dilacak git.
