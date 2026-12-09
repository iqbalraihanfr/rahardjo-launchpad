# Handoff Kanonis — Rahardjo Launchpad (`intern-sumopod`)

Status produksi terakhir terverifikasi pada 10 Desember 2026 (WIB). [Demo publik](https://launchpad.rahardjo.dev) · [Repositori publik](https://github.com/iqbalraihanfr/rahardjo-launchpad) · [Panduan deploy](DEPLOY_COOLIFY.md) · [Bukti verifikasi](VERIFICATION.md)

## Keputusan aktif

- **Stack (SMP-004).** Go + PostgreSQL 16 dengan konsol HTML/CSS/JS modular melalui `embed.FS`. Benchmark Go dan Rust menunjukkan latensi dan throughput sebanding dengan penghematan RSS sekitar 20 MiB untuk Rust pada 250 stream. Keputusan tetap Go. [Hasil benchmark](../bench/streaming-proxy/RESULTS.md)
- **Control plane (SMP-002).** Coolify menjalankan web Go stateless (256 MiB, 0,5 CPU) dan PostgreSQL terisolasi (512 MiB). Aplikasi produksi tidak memasang `/var/run/docker.sock` dan menolak `LAUNCHPAD_LOCAL_DOCKER=1`.
- **Akun dan pembayaran (SMP-005).** Sesi `scs/v2` disimpan di Postgres. Supabase Auth menggunakan proyek khusus yang terpisah, PKCE S256, dan verifikasi JWKS. Integrasi SumoPod Managed Payment Sandbox membuat order QRIS dan menerima webhook Svix idempoten tanpa uang nyata.
- **Pod (SMP-006).** `remote-docker` memakai `cmd/runnerd` pada profil Colima terisolasi melalui Cloudflare Tunnel. Permintaan ditandatangani HMAC-SHA256 `LPR1` dengan nonce sekali pakai. Saat runner offline, deploy gagal aman dengan pengembalian kredit.
- **AI Gateway.** `/v1/chat/completions` memakai Google AI Studio free tier dengan `gemini-4-hydrogen`, fallback Gemini 3.x, circuit breaker 60 detik, serta penyesuaian saldo berdasarkan penggunaan token dan pengembalian kredit saat upstream gagal.

## Bukti produksi terakhir

- Coolify merilis `49481ec` pada 10 Desember 2026 pukul 00:55 WIB. `GET /healthz` mengembalikan `production`, `db: ok`, `runtime: remote-docker`, `googleAuth: true`, `liveAIUpstream: true`, `sumoPodSandbox: true`, dan `starterCredits: 50`.
- Akun baru mendapat satu hibah 50 kredit. Deploy, pembacaan log, dan penghentian `heartbeat-worker` berhasil. AI Playground menagih 2 kredit, lalu simulasi auto-refund mempertahankan saldo. Pergantian akun dan tampilan 360 px lulus.
- Order SumoPod Sandbox minimum Rp1.000 berhasil dibuat dan checkout terbuka. Order masih `pending`. Kredit dari webhook dan pengiriman ulang belum terverifikasi untuk rilis ini. Penerimaan webhook Svix pada rilis sebelumnya tercatat pada 9 Desember. [Bukti verifikasi](VERIFICATION.md)
- Google OAuth berstatus **In production** setelah halaman privasi dan ketentuan ditautkan. Redirect Supabase PKCE S256 terverifikasi. Google menyatakan verifikasi scope tidak diperlukan dan menampilkan pemberitahuan bahwa branding belum ditampilkan kepada pengguna.

## Operasional demo

- Coolify memakai `STARTER_CREDITS=50` dan `ALLOW_SANDBOX_SIMULATOR=1`. Jalur ulasan mencakup daftar akun, deploy dan baca log pod, lalu jalankan satu permintaan AI.
- Nyalakan Colima, `runnerd`, dan `cloudflared` saat demo pod berlangsung.
- Langkah lanjutan mencakup VM sandbox khusus 24/7 dengan Cloudflare Access service token, batas RPM/TPM per API key melalui Redis, dan settlement untuk SSE `stream: true`.
