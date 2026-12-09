# Handoff Kanonis — Rahardjo Launchpad (`intern-sumopod`)

Status produksi terakhir terverifikasi pada 9 Desember 2026 (WIB). [Demo publik](https://launchpad.rahardjo.dev) · [Repositori publik](https://github.com/iqbalraihanfr/rahardjo-launchpad) · [Panduan deploy](DEPLOY_COOLIFY.md) · [Bukti verifikasi](VERIFICATION.md)

## Keputusan aktif

- **Stack (SMP-004).** Go + PostgreSQL 16 dengan konsol HTML/CSS/JS modular melalui `embed.FS`. Benchmark Go dan Rust menunjukkan latensi dan throughput sebanding dengan penghematan RSS sekitar 20 MiB untuk Rust pada 250 stream. Keputusan tetap Go. [Hasil benchmark](../bench/streaming-proxy/RESULTS.md)
- **Control plane (SMP-002).** Coolify menjalankan web Go stateless (256 MiB, 0,5 CPU) dan PostgreSQL terisolasi (512 MiB). Aplikasi produksi tidak memasang `/var/run/docker.sock` dan menolak `LAUNCHPAD_LOCAL_DOCKER=1`.
- **Akun dan pembayaran (SMP-005).** Sesi `scs/v2` disimpan di Postgres. Supabase Auth menggunakan proyek khusus yang terpisah, PKCE S256, dan verifikasi JWKS. Integrasi SumoPod Managed Payment Sandbox membuat order QRIS dan menerima webhook Svix idempoten tanpa uang nyata.
- **Pod (SMP-006).** `remote-docker` memakai `cmd/runnerd` pada profil Colima terisolasi melalui Cloudflare Tunnel. Permintaan ditandatangani HMAC-SHA256 `LPR1` dengan nonce sekali pakai. Saat runner offline, deploy gagal aman dengan pengembalian kredit.
- **AI Gateway.** `/v1/chat/completions` memakai Google AI Studio free tier dengan `gemini-4-hydrogen`, fallback Gemini 3.x, circuit breaker 60 detik, serta penyesuaian saldo berdasarkan penggunaan token dan pengembalian kredit saat upstream gagal.

## Bukti produksi terakhir

- `GET /healthz` mengembalikan `production`, `db: ok`, `runtime: remote-docker`, `googleAuth: true`, `liveAIUpstream: true`, dan `sumoPodSandbox: true`.
- Sandbox QRIS dan webhook Svix terverifikasi lewat akun uji pemilik. Deploy pod nyata, inspeksi isolasi container, baca log, dan penghentian pod berhasil. Aplikasi produksi lain di VPS yang sama mengembalikan HTTP 200.
- Redirect Google ke Supabase PKCE dan CSP ketat (`script-src 'self'; style-src 'self'`) terverifikasi. Google OAuth masih tercatat dalam mode Testing pada verifikasi terakhir.

## Rilis berikutnya dan operasional demo

- Setelah rilis SMP-007, atur `STARTER_CREDITS=50` dan cek bahwa akun baru menerima hibah satu kali. Jalur ulasan mencakup daftar akun, deploy dan baca log pod, lalu jalankan satu permintaan AI.
- Nyalakan Colima, `runnerd`, dan `cloudflared` saat demo pod berlangsung. Jika Google OAuth masih dalam mode Testing, tambahkan akun penguji yang berwenang ke daftar Google Test Users.
- Langkah lanjutan mencakup VM sandbox khusus 24/7 dengan Cloudflare Access service token, batas RPM/TPM per API key melalui Redis, dan settlement untuk SSE `stream: true`.
