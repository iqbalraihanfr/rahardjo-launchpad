# Verification Evidence Log — Rahardjo Launchpad

This log records checks chronologically. The last section shows the latest verified production state. Earlier sections describe the versions tested at the time.

Verified locally on `2026-12-09` (WIB) against PostgreSQL 16 (`postgres:16-alpine`, `--memory=512m`) and isolated Colima Docker (`29.5.2`, `busybox:1.37`).

---

## 1. Automated Go Vet & Race-Detector Suite

Command:
```bash
go vet ./... && go test -race -v -count=1 ./...
```

Observed results:
- `rahardjo.dev/launchpad/internal/payment` — **PASS** (`2.722s`)
  - `TestVerifySvixSignature`: verified Svix `v1,<base64>` (`whsec_` secret), multi-signature header parsing, tampered body rejection, and stale timestamp (`> 5m`) rejection.
  - `TestVerifyLocalHMAC`: verified timestamped HMAC-SHA256 verification, tampered body rejection, and future clock-skew rejection.
- `rahardjo.dev/launchpad/internal/server` — **PASS** (`12.214s`)
  - `TestFailClosedProdDockerGuard`: confirmed `config.Validate()` fails closed when `APP_ENV=production` and `LAUNCHPAD_LOCAL_DOCKER=1` are combined, while allowing `APP_ENV=production` with `LAUNCHPAD_LOCAL_DOCKER=0`.
  - `TestAuthAndTenantIsolation`: confirmed HTTPS production config enforces `APP_ORIGIN` allowlist (allowing loopback only on `GET /healthz`), issues `__Host-lp_session` (`Secure=true`, `HttpOnly=true`, `SameSite=Lax`), validates `bcrypt` login, rejects cross-tenant access (`404`) on pods, top-up confirmations, and logout invalidation (`401`).
  - `TestWebhookSignatureAnd16ParallelIdempotency`: rejected tampered HMAC (`401`), expired timestamp (`401`), and invalid Svix signature (`401`); fired **16 parallel identical signed webhooks** -> **exactly 1 applied (`balance=100`, `SUM(ledger)=100`)**; verified Svix `/api/webhooks/sumopod` credits once (`balance=150`) and ignores replay (`applied=false`).
  - `TestAIGateway50ParallelOverspendProtection`: funded account with `80` credits (`8` credits/request -> covers `10` requests) and fired **50 concurrent `POST /v1/chat/completions`** requests with `Authorization: Bearer sk-rlp-...` -> **10 returned HTTP 200**, **40 returned HTTP 402**, final `balance=0`, `SumLedger=0`.
  - `TestAIUpstreamFailureAutoRefund`: simulated upstream HTTP 500 error -> gateway returned HTTP 502 with net balance unchanged (`100`) and ledger recording both `ai_reserve` (`-8`) and `ai_refund` (`+8`).
  - `TestPersistenceAcrossServerRestart`: confirmed user balance (`82`), 3 ledger entries (`+100`, `-10`, `-8`), and deployment record survive full `Server` re-instantiation against the same PostgreSQL database.
  - `TestRateLimiterEnforced`: confirmed 21st failed login attempt within 1 minute returns HTTP `429`.

---

## 2. Static Production Binary Cross-Compilation

Command:
```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tmp/launchpad-linux-amd64 ./cmd/launchpad
```

Observed output:
- Built cleanly with zero CGO dependencies; static `linux/amd64` binary size: **`11M`**.

---

## 3. Real Local Hardened Docker E2E Smoke Test (`LAUNCHPAD_LOCAL_DOCKER=1`)

Tested live HTTP binary on `127.0.0.1:8089` against local PostgreSQL (`127.0.0.1:5433`) and Colima Docker (`busybox:1.37`):

1. `GET /healthz` -> `{"appEnv":"development","db":"ok","runtime":"local-docker","status":"ok"}`
2. `POST /api/register` -> provisioned user + single-display `sk-rlp-...` API key
3. `POST /api/topups` (`amount=100`) + 2x `POST /api/sandbox/confirm`:
   - Call #1: `{"applied":true,"balance":100,"signedReplay":true}`
   - Call #2 (Replay): `{"applied":false,"balance":100,"signedReplay":true}`
4. `POST /api/projects` (`template="heartbeat-worker"`, cost `10`) -> `status="running"`, `balance=90`
5. `docker inspect` verification on launched container:
   - `Running=true`
   - `User=65534:65534`
   - `ReadonlyRootfs=true`
   - `NetworkMode=none`
   - `CapDrop=[ALL]`
   - `SecurityOpt=[no-new-privileges]`
   - `Memory=33554432` (32 MiB)
   - `NanoCpus=100000000` (0.10 CPU)
   - `PidsLimit=16`
6. `GET /api/projects/{id}/logs` -> returned `pod-heartbeat id=... tick=1`
7. `POST /v1/chat/completions` with `Bearer sk-rlp-...` -> `HTTP/1.1 200 OK`, `X-Launchpad-Balance: 82`, `X-Launchpad-Credits-Charged: 8`, `usage.total_tokens=38`
8. `POST /api/projects/{id}/stop` -> `status="stopped"`, `docker ps --filter label=dev.rahardjo.launchpad=demo` confirmed 0 leftover containers.

---

## 4. Isolated Go vs Rust SSE Streaming Proxy Benchmark (`bench/streaming-proxy/`)

Measured head-to-head on macOS Apple M1 (8 cores, loopback, 500 requests per run after warm-up, ~300 ms / 3281-byte mock SSE stream; full methodology & caveats in [bench/streaming-proxy/RESULTS.md](../bench/streaming-proxy/RESULTS.md)):

- **Parity & tests:** Both proxies returned `401` on missing/invalid bearer tokens, produced byte-identical 3281-byte SSE streams (`cmp` verified), and passed `go test ./...` + `cargo test --release` + `cargo check`.
- **Binaries & cold builds:** `go-proxy-bin` = `6,054,626` bytes (`8.77s` cold build); `rust-proxy-bin` = `2,147,632` bytes (`26.01s` cold `--release` build, 101 crates).

| Proxy | Conc | OK | p50 ms (R1 / R2) | p95 ms (R1 / R2) | p99 ms (R1 / R2) | req/s (R1 / R2) | Err % | Idle RSS MiB | Peak RSS MiB (R1 / R2) |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| Go (`net/http`) | 100 | 500/500 | 323.7 / 323.2 | 340.4 / 326.4 | 341.1 / 327.0 | 305.8 / 308.9 | 0.00% | 15.3 / 15.8 | 24.7 / 26.6 |
| Rust (`Axum`) | 100 | 500/500 | 324.1 / 324.3 | 326.0 / 335.3 | 326.4 / 335.8 | 308.5 / 306.4 | 0.00% | 4.6 / 5.2 | 10.0 / 10.0 |
| Go (`net/http`) | 250 | 500/500 | 312.4 / 325.1 | 335.9 / 336.5 | 336.3 / 339.3 | 766.6 / 753.6 | 0.00% | 15.9 / 17.2 | 42.1 / 39.1 |
| Rust (`Axum`) | 250 | 500/500 | 325.2 / 319.6 | 352.8 / 334.6 | 356.4 / 338.4 | 727.1 / 758.1 | 0.00% | 4.8 / 4.8 | 19.4 / 20.2 |

**Verdict:** Keep **Go only**. Latency and throughput are equal within run-to-run noise; Rust's ~20 MiB RSS saving at 250 concurrent streams is negligible relative to multi-second real LLM stream durations and does not justify dual-stack operational overhead.

---

## 5. Live Option B Production Verification (`https://launchpad.rahardjo.dev`)

Verified on `2026-12-09` (WIB) after deploying commit `114b72e` via Coolify using [docker-compose.coolify.yml](../docker-compose.coolify.yml) with TLS over Cloudflare DNS-only:

- **Container isolation & resource caps (`docker inspect`):**
  - App & PostgreSQL containers running healthy (`postgres:16-alpine` + static Go multi-stage `alpine:3.21` binary).
  - App container `mounts=` is **empty** (zero `/var/run/docker.sock` mount), `Memory=268435456` (`256m`), `NanoCpus=500000000` (`0.5` CPU).
- **HTTPS health & security headers (`curl -4`):**
  - `GET https://launchpad.rahardjo.dev/healthz` -> `{"appEnv":"production","db":"ok","runtime":"simulated","status":"ok"}`
  - `HEAD https://launchpad.rahardjo.dev/` -> `HTTP/2 200`, `cache-control: no-store`, `content-security-policy: default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'`, `referrer-policy: no-referrer`, `x-content-type-options: nosniff`, `x-frame-options: DENY`.
- **Live E2E vertical slice (`curl -4`):**
  1. `POST /api/register` -> `201`, issued `Set-Cookie: __Host-lp_session=<REDACTED>; Path=/; Max-Age=86400; HttpOnly; Secure; SameSite=Lax` and `sk-rlp-...` key.
  2. `POST /api/topups` (`amount=100`) + 2x `POST /api/sandbox/confirm`:
     - Call #1 -> `{"applied": true, "balance": 100, "signedReplay": true}`
     - Call #2 (duplicate replay) -> `{"applied": false, "balance": 100, "signedReplay": true}`
  3. `POST /api/projects` (`template="heartbeat-worker"`) -> `{"status": "simulated", "runtime": "simulated", "securityScore": 100, "balance": 90}`.
  4. `POST /v1/chat/completions` (`Bearer sk-rlp-...`, `gpt-4o-mini`) -> `HTTP/2 200`, `x-launchpad-balance: 82`, `x-launchpad-credits-charged: 8`, `total_tokens: 38` (`mock-local` Rp0 upstream).
  5. `POST /api/projects/{id}/stop` -> `{"status": "stopped"}`.
- **Zero-regression & host headroom:**
  - Co-hosted production applications returned HTTP 200.
  - Shared VPS available memory after deploy: `4499 MiB` / `7623 MiB`.

---

## 6. Tactile UI/UX Overhaul, Strict CSP & Live Browser Click-Through (`fe14dea` -> `41c9c1b`)

Verified on `2026-12-09` (WIB) after deploying commits `fe14dea` (Tactile UI/UX rebuild, `gemini-4-hydrogen` / SumoPod Sandbox backend readiness, strict CSP) and `41c9c1b` (`isPaidStatus` fix for backend `completed` payment rows) to `https://launchpad.rahardjo.dev` via Coolify:

- **Container isolation & build health (`docker inspect` & `docker ps`):**
  - Launchpad and PostgreSQL 16 containers reported healthy.
  - `mounts=` empty (zero `/var/run/docker.sock` mount), `Memory=268435456` (`256m`), `NanoCpus=500000000` (`0.5` CPU).
- **Local unit/integration & JS checks (`41c9c1b`):**
  - `node --check internal/web/assets/app.js` -> exit `0`
  - `go vet ./...` -> exit `0`
  - `go test -race -count=1 ./...` -> `internal/payment` `1.588s`, `internal/server` `9.313s` (all pass)
- **Live HTTPS, Strict CSP & Embedded Assets (`curl -4`):**
  - `GET https://launchpad.rahardjo.dev/healthz` -> `{"aiModel":"gpt-4o-mini","appEnv":"production","db":"ok","liveAIUpstream":false,"runtime":"simulated","status":"ok","sumoPodSandbox":false}`
  - `HEAD https://launchpad.rahardjo.dev/` -> `HTTP/2 200`, `cache-control: no-store`, `content-security-policy: default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'` (nol `'unsafe-inline'`), `referrer-policy: no-referrer`, `x-content-type-options: nosniff`, `x-frame-options: DENY`.
  - `GET /assets/styles.css` -> `200`, `GET /assets/app.js` -> `200`.
- **Live Browser End-to-End Click-Through (`https://launchpad.rahardjo.dev/`, `window.__errs` = `[]`):**
  1. **Auth & Theme + Mobile Overflow:** Kartu masuk/daftar terpusat `440px`, footnote lingkup sandbox, validasi inline menolak underscore dan menerima tanda hubung, toggle Radix Sand Light (`rgb(249, 249, 248)`) / Dark (`rgb(8, 8, 7)`), viewport ponsel `390×844` menghasilkan `scrollWidth === 390` (nol overflow horizontal).
  2. **Key Reveal Modal:** Registrasi membuka modal sekali tampil dengan prefix `sk-rlp-`, tombol lanjut terkunci sampai checkbox persetujuan dicentang.
  3. **Overview & Billing Idempotency:** Overview menampilkan saldo awal `0 kredit` dan CTA `"Top up saldo"`. Di `#/billing`, webhook bertanda tangan untuk order 100 kredit mengubah saldo menjadi `100 kredit` dan ledger `+100`. Setelah perbaikan `41c9c1b`, order 50 kredit beralih dari `"Menunggu webhook…"` ke `"Pembayaran diterima"` dengan status `"Lunas"` dan saldo `82 -> 132 kredit`. Uji replay duplikat mempertahankan saldo `132 kredit`.
  4. **Pods Drawer & Confirm Modal:** Deploy pod uji mengurangi saldo `100 -> 90 kredit`. Tombol `Log` membuka drawer dengan 6 fakta hardening dan log runner. Tombol `Hentikan` memunculkan dialog konfirmasi sebelum mengubah status pod ke `stopped`.
  5. **AI Gateway, Refund & Snippets:** `Model: gpt-4o-mini` menghasilkan jawaban + struk `model gpt-4o-mini · upstream mock-local · 22/22 token · -8 kredit · saldo 82 kredit`; simulasi gagal upstream memicu auto-refund (`0 kredit ditagih (auto-refund) · saldo tetap 82 kredit`); toggle snippet `Python OpenAI` (`#codeSnippet`) & `curl` berjalan mulus.
  6. **Mobile Console (`390×844`) & Logout:** `mobile-nav` fixed di bawah (`56px`, `top: 788`, `bottom: 844`), `scrollWidth: 375 <= innerWidth: 390`, logout kembali ke `#authView` dengan `0` JS error maupun pelanggaran CSP.
- **Zero-regression & host headroom pasca-`41c9c1b`:**
  - Co-hosted production applications returned HTTP 200.
  - Shared VPS `free -m`: `4493 MiB` available / `7623 MiB` total.

---

## 7. Live Google AI Studio, Dynamic Token Settlement, 60s Circuit Breaker, Tactile Motion & T2 Hardening (`6f56b70` -> `70614bd`)

Verified on `2026-12-09` (WIB) after deploying commits `6f56b70` (AI model failover chain, CSS sliding transitions, layered focus halos, `#envBadge` removal) and `70614bd` (dynamic token settlement + partial refund, 60s per-model circuit breaker, empty-content retry guard, `handleSandboxConfirm` `provider == "sandbox"` guard, idempotent `SettleAIUsage`/`RefundAIUsage` SQL guards, constant-time `handleLogin`) to `https://launchpad.rahardjo.dev` via Coolify:

- **Container isolation & secret verification (`docker ps`, `docker inspect`, `sha256sum`):**
  - Launchpad and PostgreSQL 16 containers reported healthy.
  - `mounts=` empty (zero `/var/run/docker.sock` mount), `Memory=268435456` (`256m`), `NanoCpus=500000000` (`0.5` CPU).
  - The deployed Google AI Studio key matched the configured secret.
- **Local unit, integration & CSP checks (`70614bd`):**
  - `node --check internal/web/assets/app.js`, zero `transition: all`, zero inline `style=` / `.style`, zero `envBadge`, zero personal home paths.
  - `go vet ./...` -> exit `0`
  - `go test -race -count=1 ./...` -> `internal/ai` `2.155s`, `internal/payment` `2.143s`, `internal/server` `29.146s` (all pass, including `TestOpenAIUpstreamCircuitBreakerSkipsCooledModel`, `TestOpenAIUpstreamEmptyContentTriggersFailover`, `TestCalculateTokenCredits`, `TestAIDynamicTokenSettlementAndIdempotentStoreGuards`, and `provider != "sandbox"` HTTP `403` guard).
- **Google AI Studio upstream observation (`curl -4`, free tier):**
  - `gemini-4-hydrogen` (`models/gemini-4-hydrogen`) and `gemini-3.8-flash` (`models/gemini-3.8-flash`) both existed on the account and temporarily returned `HTTP 503 UNAVAILABLE` (`This model is currently experiencing high demand`).
  - `gemini-2.5-flash` and `gemini-3-flash-preview` returned `HTTP 200 OK`; live Coolify deployment ran `AI_UPSTREAM_MODEL=gemini-4-hydrogen` with `AI_UPSTREAM_FALLBACK_MODELS=gemini-2.5-flash,gemini-3-flash-preview` and `AI_REASONING_EFFORT=low`.
- **Live Browser End-to-End Verification (`https://launchpad.rahardjo.dev/`, `window.__errs` = `[]`):**
  1. **UI Polish & Pure-CSS Sliding Motion:** `#envBadge` is `null` (big `PRODUCTION` badge removed). Computed `transitionProperty` on `.rail-nav::before` and `.seg-track::before` is `transform, background-color, box-shadow` (observed transforms `matrix(1, 0, 0, 1, 0, 38)` -> `114` across sidebar tabs; `0` -> `109px` across `Terang`/`Gelap`), Billing preset `500 kredit` switches `aria-pressed="true"`. Mobile `390×844` confirmed `.mobile-nav::after` `transitionProperty: "transform"` (`matrix(1, 0, 0, 1, 89.75, 0)`) and `scrollWidth: 375 <= innerWidth: 390`.
  2. **Live Gemini Reply, Failover & Dynamic Token Settle (Prompt #1 & #2):**
     - Prompt #1 returned real Gemini response via automatic failover: `model gemini-2.5-flash (failover dari gemini-4-hydrogen) · upstream openai-compatible · 15/52 token · reserve 8 -> tagih 1 kredit (refund +7) · saldo 131 kredit` (`14127 ms`).
     - Prompt #2 returned real Gemini response cleanly: `model gemini-2.5-flash (failover dari gemini-4-hydrogen) · upstream openai-compatible · 11/42 token · reserve 8 -> tagih 1 kredit (refund +7) · saldo 130 kredit` (`13166 ms`).
     - Simulated error `#btnTestRefund` kept balance intact (`Simulasi error upstream · 0 kredit ditagih (auto-refund) · saldo tetap 130 kredit`).
     - `#/billing` ledger recorded matching `ai_reserve -8` (`124`), `ai_settle_refund +7` (`131`), `ai_reserve -8` (`123`), `ai_settle_refund +7` (`130`), `ai_reserve -8` (`122`), and `ai_refund +8` (`130`).
- **Live OpenAI API Smoke Check (`curl -4` / Python HTTPS client against `https://launchpad.rahardjo.dev`):**
  - `GET /healthz` -> `{"aiModel":"gemini-4-hydrogen","appEnv":"production","db":"ok","liveAIUpstream":true,"runtime":"simulated","status":"ok","sumoPodSandbox":false}`
  - `GET /v1/models` (`HTTP 200`) -> `['gemini-4-hydrogen', 'gemini-2.5-flash', 'gemini-3-flash-preview']`
  - `POST /v1/chat/completions` (`HTTP 200`, `model: "gpt-4o-mini"` aliased) -> returned real Gemini response (`model: gemini-2.5-flash`, `prompt_tokens: 14`, `completion_tokens: 23`, `total_tokens: 37`) with exact FinOps headers:
    - `X-Launchpad-Credits-Reserved: 8`
    - `X-Launchpad-Credits-Charged: 1`
    - `X-Launchpad-Credits-Refunded: 7`
    - `X-Launchpad-Balance: 19` (from 20 confirmed top-up)
    - `X-Launchpad-Upstream-Model: gemini-2.5-flash`
- **Zero-regression & host headroom after deployment:**
  - Co-hosted production applications returned HTTP 200.
  - Shared VPS `free -m`: `4498 MiB` available / `7623 MiB` total.

## 8. Descending Gemini 3.x Ladder, Attempt Timeout & Theme Switcher (`e182123`)

- **Local Quality Gate (`e182123`):**
  - `node --check internal/web/assets/theme.js internal/web/assets/app.js` -> exit `0`
  - Static CSP & motion hygiene: inline `style=` count `0`, `.style` mutation count `0`, `transition: all` count `0`, zero personal home paths.
  - `go vet ./...` -> exit `0`
  - `go test -race -count=1 ./...` -> `internal/ai` `1.962s`, `internal/payment` `1.814s`, `internal/server` `27.440s` (including `TestOpenAIUpstreamTimeoutTriggersFailoverAndCooldown`, `TestCalculateTokenCredits` for `gemini-3.5-flash-lite` 1 kredit & `gemini-3.6-flash` 2 kredit, dan `TestThemeAssetServedWithStrictCSP`).
- **Google AI Studio Descending Model Probe (2026-12-09 ~20:48 WIB, free tier):**
  - `gemini-4-hydrogen` / `gemini-3.8-flash` -> intermittent `HTTP 503` (*high demand*)
  - `gemini-4-neon` -> `HTTP 429` (*quota limit 0*)
  - `gemini-3.7-flash` -> request timeout (`15s`)
  - `gemini-3.6-flash`, `gemini-3.5-flash`, `gemini-3.5-flash-lite` -> `HTTP 200 OK`
- **Live Coolify deployment:**
  - `docker ps` -> `launchpad` (`e182123`) & `postgres:16-alpine` keduanya `(healthy)`
  - `docker inspect` -> `mounts=[]`, `binds=<no value>`, `mem=268435456` (`256m`), `cpus=500000000` (`0.5`), `LAUNCHPAD_LOCAL_DOCKER=0`, `APP_ENV=production`
  - Env gateway aktif: `AI_UPSTREAM_MODEL=gemini-4-hydrogen`, `AI_UPSTREAM_FALLBACK_MODELS=gemini-3.8-flash,gemini-3.7-flash,gemini-3.6-flash,gemini-3.5-flash,gemini-3.5-flash-lite`
  - `curl -4` pada `/` & `/assets/theme.js` -> `HTTP/2 200` dengan header `Content-Security-Policy` ketat (`script-src 'self'; style-src 'self'`, nol `'unsafe-inline'`).
- **Live OpenAI API Smoke Check (`https://launchpad.rahardjo.dev`, IPv4):**
  - `GET /v1/models` (`HTTP 200`) -> `['gemini-4-hydrogen', 'gemini-3.8-flash', 'gemini-3.7-flash', 'gemini-3.6-flash', 'gemini-3.5-flash', 'gemini-3.5-flash-lite']` (tanpa fallback ke `gemini-2.5-flash` atau `gemini-3-flash-preview`).
  - `POST /v1/chat/completions` #1 (`HTTP 200`, `6.25s`) -> langsung dilayani `gemini-4-hydrogen` (`Reserved=8`, `Charged=2`, `Refunded=6`, `Balance=98`, `prompt_tokens=68, completion_tokens=15, total_tokens=359`).
  - `POST /v1/chat/completions` #2 (`HTTP 200`, `13.94s`) -> otomatis turun tangga model ke **`gemini-3.6-flash`** (`Reserved=8`, `Charged=2`, `Refunded=6`, `Balance=96`, `prompt_tokens=9, completion_tokens=11, total_tokens=171`).
- **Live Browser Verification (`https://launchpad.rahardjo.dev/`, `window.__errs=[]`, `window.__csp=[]`):**
  - Zero-FOUC `<head>` script `/assets/theme.js` memigrasikan `lp_theme` lama -> `lp_appearance` (`lp_appearance="dark"`), `window.LaunchpadTheme` frozen, `data-theme-toggled` awal `null` (ikon tidak berputar saat muat halaman).
  - Tombol tema (`viewBox="0 0 256 256"` Phosphor Duotone Sun/Moon) terverifikasi di `#authView`, `.panel-strip` desktop (`36×36`), dan `.mobile-topbar` (`390×844`, `scrollWidth: 390 <= innerWidth: 390`); `.rail-foot` bebas segmen tema (`railFootSegTracks: 0`).
  - Uji klik `#authView` (`dark -> light`), klik desktop `.panel-strip` (`light -> dark`), keyboard `Enter` (`dark -> light`), dan tap mobile (`light -> dark`) seluruhnya mulus dengan **0 JS error** dan **0 pelanggaran CSP**.
- **Zero-regression & host headroom after deployment:**
  - Co-hosted production applications returned HTTP 200.
  - Shared VPS `free -m`: `4500 MiB` available / `7623 MiB` total.

## 9. Radix Slate SaaS UI, SCS + Supabase Auth (`SMP-005`), Live SumoPod Sandbox E2E & Mobile/Responsive Fixes (`ffe2d75` -> `81a1d64`)

Verified on `2026-12-09` (WIB) across commits `ffe2d75` (Radix Slate tokens, SVG QR renderer `qr.js`, `alexedwards/scs/v2` + `pgxstore` sessions, Supabase PKCE/JWKS `keyfunc/v3`, `event_type` SumoPod webhook hardening), `b292b68` (real-SaaS copy cleanup, removal of forced onboarding API key modal, dynamic `/auth/v1/settings` Google OAuth gate), and `81a1d64` (responsive `.grid-2` <=960px + `.fact-row dd` wrapping fix) on live `https://launchpad.rahardjo.dev`:

- **Local Quality Gate (`b292b68` & `81a1d64`):**
  - `node --check internal/web/assets/theme.js internal/web/assets/qr.js internal/web/assets/app.js` -> exit `0`
  - Static CSP & path hygiene: inline `style=` count `0`, `.style` mutation count `0`, `transition: all` count `0`, zero personal home paths.
  - `go vet ./...` -> exit `0`
  - `go test -race -count=1 ./...` on `b292b68` -> all packages PASS (`internal/ai` `2.086s`, `internal/auth` `1.955s` including `TestGoogleEnabledCachingAndFailClosed`, `internal/payment` `1.951s`, `internal/server` `29.555s` including `TestSupabaseGoogleOAuthPKCEFlow` with enabled & disabled `/auth/v1/settings` cases).
  - Quick verification after CSS-only edit `81a1d64`: `go test -count=1 ./internal/web/... ./internal/auth/... ./internal/ai/... ./internal/payment/...` PASS (`internal/auth` `0.623s`, `internal/ai` `0.745s`, `internal/payment` `0.617s`).
- **Live Coolify deployment:**
  - Launchpad and PostgreSQL 16 containers reported healthy.
  - `docker inspect` -> `mounts=[]`, `binds=<no value>`, `Memory=268435456` (`256m`), `NanoCpus=500000000` (`0.5` CPU), `LAUNCHPAD_LOCAL_DOCKER=0`, `APP_ENV=production`.
  - Strict CSP headers (`HEAD /`, `/assets/theme.js`, `/assets/qr.js` -> `HTTP/2 200`): `default-src 'none'; script-src 'self'; style-src 'self'` (nol `'unsafe-inline'`).
- **Dynamic Supabase Auth & Session Verification (separate dedicated Supabase project):**
  - `GET /healthz` -> `{"aiModel":"gemini-4-hydrogen","appEnv":"production","db":"ok","googleAuth":false,"liveAIUpstream":true,"runtime":"simulated","status":"ok","sumoPodSandbox":true}`.
  - Dynamic `/auth/v1/settings` gate verified live: while Google provider lacks Client ID/Secret on Supabase (`Disabled`), UI hides `"Lanjutkan dengan Google"` and `GET /api/auth/google/start` returns `HTTP/2 303` -> `/?authError=Login+Google+belum+diaktifkan.` (never exposing raw Supabase `400` JSON).
  - Pre-gate probe (`ffe2d75`) verified PKCE S256 redirect URL + `__Host-lp_pkce` (`Path=/; Max-Age=600; HttpOnly; Secure; SameSite=Lax`) and `__Host-lp_session` SCS PostgreSQL-backed cookie (`Secure; HttpOnly; SameSite=Lax`).
- **Live Rp0 SumoPod Managed Payment Sandbox E2E Webhook & Live Gemini Settlement:**
  - `Save & Test` webhook from SumoPod Managed Payment Sandbox (`Rahardjo Launchpad`) to `https://launchpad.rahardjo.dev/api/webhooks/sumopod` returned `Response: 200`.
  - Live `POST /api/topups` created a sandbox QRIS order for 10,000 demo credits on the owner smoke-test account. The pending order appeared in the provider dashboard with a sandbox checkout link.
  - SumoPod Sandbox `Simulate Payment` delivered a live Svix `payment.completed` webhook. The ledger recorded `+10000` (`source: "sumopod-webhook"`), the order became `completed`, and the balance reached `10000`.
  - The same account called `POST /api/ai` and received HTTP 200 via the Gemini fallback ladder (`gemini-4-hydrogen -> gemini-3.6-flash`, `11/27` tokens / `354` total). The gateway reserved 8 credits, charged 2, refunded 6, and left a balance of 9998.
- **Browser Visual Verification (PNG screenshot inspection, `window.__errs=[]`, `window.__csp=[]`):**
  - `#authView` Dark & Light (`b292b68`): cool Radix Slate ground (`#09090b` / `#f9f9fb`), pinned top-right `ModeToggle` (`data-vt-origin` View Transition + clockwise rotation), crisp `8px`/`6px` `SegmentedControl`, clean SaaS copy (`© Rahardjo Launchpad`, placeholder `Contoh: nama-anda`), Google button cleanly hidden.
  - Onboarding & Console (`b292b68` -> `81a1d64`): registration lands directly on `#/overview` with `#keyModalBackdrop` hidden (no forced modal; modal opens only when clicking `Buat API key` in `#/ai`), no `#stripStatus` debug bar, live `10.000` top-up renders `sumo.sandbox.pymnt.global` checkout link with simulator controls hidden, `#accountMenu` `"Ikuti tema sistem"` switches cleanly, mobile `390×844` `scrollWidth=375 <= 390`, and desktop split `777×794` (`81a1d64`) stacks `.grid-2` cleanly (`458px` single column) with `endpointRightOverflowsCard=false`.
- **Zero-regression host check pasca-`81a1d64`:**
  - Co-hosted production applications returned HTTP 200.

## 10. Remote Hardened Pod Runner (`cmd/runnerd` + Cloudflare Tunnel), Google OAuth Live, Phosphor Icons & Opus Audit Remediation (`eba509b`)

Verified locally and live on `https://launchpad.rahardjo.dev` (`2026-12-09` WIB) with zero `/var/run/docker.sock` mounted on the shared Coolify VPS (`LAUNCHPAD_LOCAL_DOCKER=0`, Option B preserved):

- **Local Quality Gate (`eba509b`):**
  - `node --check internal/web/assets/app.js` -> PASS (`NODE_OK`)
  - Static hygiene check -> `0` secrets / personal home paths
  - `grep -n 'viewBox="0 0 24 24"' internal/web/index.html` -> only line `35` (Google `G` logo); all other UI icons converted to Phosphor `viewBox="0 0 256 256"` (`fill="currentColor"`)
  - `go vet ./...` -> PASS (exit `0`)
  - `go test -race -count=1 ./...` -> **PASS** across all packages (`cmd/runnerd`, `internal/ai`, `internal/auth`, `internal/config`, `internal/payment`, `internal/runner`, `internal/server`), including Opus `H-A`, `H-B`, `M-1`, `M-2`, `LPR1` HMAC replay/skew/boot-floor/nonce guards, three-way inspect & `30s` circuit breaker, deferred stop `202`, and `starting` > `2m` sweeper tests.
- **Isolated `cmd/runnerd` & Cloudflare Tunnel (`runner.rahardjo.dev`):**
  - Dedicated Colima profile `launchpad` (`--cpu 1 --memory 1 --disk 10`) pinned with `linux/arm64` `busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec`, zero unrelated containers.
  - `launchpad-runnerd` listening on `127.0.0.1:8787` behind `cloudflared` tunnel `launchpad-runner` -> `POST https://runner.rahardjo.dev/v1/healthz` (unsigned) returned HTTP `401`.
- **Live 4-Pillar Public Production Checks (`curl -4` against `https://launchpad.rahardjo.dev`):**
  - `GET /healthz` -> `{"aiModel":"gemini-4-hydrogen","appEnv":"production","db":"ok","googleAuth":true,"liveAIUpstream":true,"runtime":"remote-docker","status":"ok","sumoPodSandbox":true}`
  - `HEAD /` -> `HTTP/2 200`, `content-security-policy: default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'`
  - Live HTML SVG inventory (`curl -4 -sS https://launchpad.rahardjo.dev/`): `viewBox="0 0 24 24"` count = `1`, `viewBox="0 0 256 256"` count = `18`
  - `GET /api/auth/google/start` returned HTTP 302 to the dedicated Supabase Google authorization endpoint with PKCE and the Launchpad callback.
- **Live Real SumoPod Sandbox Webhook + Remote Hardened Docker Pod E2E (`eba509b`):**
  1. Registered the owner smoke-test account (HTTP 201) and created a 10,000-credit SumoPod Sandbox top-up (HTTP 201).
  2. SumoPod Managed Payment Sandbox delivered a live Svix webhook event after `Simulate Payment`. The order became `completed`, the ledger recorded `+10000` (`source: "sumopod-webhook"`), and the balance reached `10000`.
  3. `POST /api/projects` using `heartbeat-worker` returned HTTP 201 with `status: "running"`, `runtime: "remote-docker"`, a balance of `9990`, and a security score of `100`.
  4. Inspection on the isolated Docker daemon confirmed the container was running with UID/GID `65534:65534`, a read-only root filesystem, no network, all capabilities dropped, no new privileges, limits of 32 MiB RAM, 0.1 CPU, and 16 PIDs, and an owner label.
  5. `GET /api/projects/{id}/logs` returned HTTP 200 and heartbeat ticks 1–5.
  6. `POST /api/projects/{id}/stop` returned HTTP 200 with `status: "stopped"`. The isolated Docker daemon showed zero remaining demo containers.
- **Zero-regression host check pasca-`eba509b`:**
  - Co-hosted production applications returned HTTP 200.

## 11. UI Polish & Security Advisor Localization (`40947bb`)

Verified locally and live on `https://launchpad.rahardjo.dev` (`2026-12-09T23:33:00+07:00`) after replacing the AI nav Sparkle icon with Phosphor Duotone `Cpu`, trimming `@sha256:...` from Pod template dropdown labels in the UI (`Heartbeat Worker (busybox)` / `Isolated Sleep Pod (busybox)` while keeping the pinned digest in backend), and localizing `ComputeSecurityAdvisor` to 100% Bahasa Indonesia SaaS copy:

- **Local QA (`40947bb`):**
  - `node --check internal/web/assets/app.js` -> PASS
  - Static hygiene: `cpu_icons=2`, `sparkle_icons=0`, `viewBox="0 0 24 24"` = `1` (Google `G` only), `viewBox="0 0 256 256"` = `18` (all Phosphor), zero personal home paths, zero `docker.sock` wording in `internal/runner/runner.go`.
  - `go vet ./...` -> PASS (exit `0`).
  - `go test -race -count=1 ./...` -> **PASS** across all packages (`cmd/runnerd` `2.679s`, `internal/ai` `1.898s`, `internal/auth` `1.854s`, `internal/config` `1.722s`, `internal/payment` `1.764s`, `internal/runner` `1.744s`, `internal/server` `35.098s`).
- **Live verification:**
  - `GET https://launchpad.rahardjo.dev/healthz` -> `{"aiModel":"gemini-4-hydrogen","appEnv":"production","db":"ok","googleAuth":true,"liveAIUpstream":true,"runtime":"remote-docker","status":"ok","sumoPodSandbox":true}`.
  - `HEAD https://launchpad.rahardjo.dev/` -> `HTTP/2 200` + strict CSP (`default-src 'none'; script-src 'self'; style-src 'self'; ...`, zero `'unsafe-inline'`).
  - Live HTML & asset checks: `cpu_icons=2`, `sparkle_icons=0`, `vb24=1`, `vb256=18`, `/assets/app.js` `shortImageName=2`.
  - Restarted local `launchpad-runnerd` + `cloudflared` tunnel: `POST https://runner.rahardjo.dev/v1/healthz` -> `401`.
  - Co-hosted production applications returned HTTP 200.

## 12. SMP-007 production release (`80cf03c`)

Verified on 10 December 2026 (WIB). Coolify started the redeploy at 00:55:34 and finished in 1 minute 32 seconds. HTTP 503 responses were observed during cutover. Production returned HTTP 200 after rollout. The runtime log showed one production startup and no panics, 5xx entries, or apparent secrets.

`go vet ./...`, `go test -race -count=1 -p 1 ./...` against PostgreSQL on `127.0.0.1:5433`, `node --check` for all asset scripts, `gofmt` on touched Go files, and the inline-style checks passed. With `AbortSignal.prototype.throwIfAborted` removed, login failed on `5df6b4a` and login, dashboard load, and logout passed on `80cf03c`.

| Live check | Result | Evidence |
| --- | --- | --- |
| Health | PASS | `/healthz` returned `production`, `db: ok`, `remote-docker`, `googleAuth: true`, `liveAIUpstream: true`, `sumoPodSandbox: true`, and `starterCredits: 50`. |
| Headers and legal | PASS | Strict CSP, HSTS, and `nosniff` were present. `/privacy`, `/terms`, and `/favicon.ico` returned 200. The auth footer linked to both legal pages. |
| Google OAuth | PASS | Start returned 302 to Supabase with `provider=google` and `code_challenge_method=s256`. The consent app was published **In production** after saving the legal URLs. Google says scope verification is unnecessary and branding is currently hidden. Verification covered the Launchpad redirect. |
| Starter credits | PASS | Registration gave 50 credits with one `starter_grant`. Logout and login preserved the balance and grant count. |
| Pod lifecycle | PASS | Rebuilt `runnerd` used the pinned image on isolated Colima. Unsigned tunnel POST returned 401. `heartbeat-worker` ran, returned 23 log ticks, and stopped. The 10-credit deploy left a balance and ledger total of 40. Zero demo containers remained. |
| AI and refund | PASS | One free-tier playground request returned a receipt for 51 prompt and 45 completion tokens, charging 2 credits. Simulated failure recorded `-8` and `+8`, leaving the balance and ledger at 38. |
| Sandbox checkout | PASS | The minimum Rp1,000 test order opened its hosted sandbox QRIS checkout. The order was `pending` with balance 38 and zero `topup` rows. |
| Sandbox settlement and resend | UNVERIFIED | The checkout offered QRIS payment and no simulation action. Google SSO reached SumoPod, where the Sandbox dashboard offered project creation and showed no existing project or webhook. No funds moved. |
| Account switch and 360 px layout | PASS | The second account showed its own starter grant and key. The first key, AI reply, and order were absent. All four views fit the 360 px viewport with zero CSP violation events during browser QA. |
