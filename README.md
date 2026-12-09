# Rahardjo Launchpad

Rahardjo Launchpad is a mini cloud platform with account management, QRIS sandbox top-ups, hardened container pods, and a credit-metered OpenAI-compatible AI gateway. The Go control plane serves a modular HTML/CSS/JS console via `embed.FS` and stores sessions, balances, and deployment records in PostgreSQL.

## Demo & Live Links

[Open the live demo](https://launchpad.rahardjo.dev) · [Coolify deployment guide](docs/DEPLOY_COOLIFY.md) · [Verification evidence](docs/VERIFICATION.md)

**60-second reviewer flow**

1. Create an account and check the 50 starter credits in the overview.
2. Deploy a **Heartbeat Worker**, open its logs, and stop it when finished. Remote Docker requires the isolated runner to be online.
3. Open **AI & API Key** and send a prompt from the AI Playground. For SDK testing, create an API key and call `POST /v1/chat/completions`.

![Launchpad overview with 50 starter credits](docs/img/overview.png)

The overview shows the new account’s 50 starter credits and service status.

![Running Heartbeat Worker and pod security checks](docs/img/pods-security.png)

The Pods view shows the running Heartbeat Worker and its five security checks.

![AI Playground response with a metered receipt](docs/img/ai-receipt.png)

The AI Playground receipt shows the model, token counts, credit charge, and remaining balance.

A walkthrough video will be added.

## Architecture

```mermaid
flowchart LR
    Client["Browser / SDK Client"] -->|"Session cookie or Bearer API key"| Web["Go Control Plane · alexedwards/scs/v2 + Postgres"]
    Web -->|"Sessions, ledger, and pod state"| PG[("PostgreSQL 16")]
    Web <-->|"Google OAuth PKCE S256 · JWKS via keyfunc/v3"| Auth["Supabase Auth / Google"]
    Web -->|"Create QRIS sandbox order"| Pay["SumoPod Managed Payment Sandbox · api-pay-sandbox.sumopod.com"]
    Pay -->|"Svix HMAC webhook"| Web
    Web -->|"LPR1 HMAC-SHA256 over Cloudflare Tunnel"| Runner["Isolated cmd/runnerd · remote-docker"]
    Runner --> Pods["Pinned busybox@sha256:a7dbc319… · --network=none · --read-only · 65534:65534 · --cap-drop=ALL"]
    Web --> Gateway["AI Gateway · /v1/chat/completions · reserve, settle, auto-refund"]
    Gateway -->|"Configured model ladder · 60s per-model circuit breaker"| AI["Google AI Studio · gemini-4-hydrogen → descending Gemini 3.x"]
```

The shared Coolify VPS runs the stateless Go app (256 MiB, 0.5 CPU) and isolated PostgreSQL (512 MiB). The production app has no `/var/run/docker.sock` mount. `config.Validate()` rejects `LAUNCHPAD_LOCAL_DOCKER=1` in production. Docker execution stays on the isolated runner host.

## Honest Matrix: Real vs Sandbox / Simulated

| Capability | Status | Implementation |
| --- | --- | --- |
| Accounts and sessions | Real | PostgreSQL-backed `alexedwards/scs/v2` sessions, bcrypt password hashes, and an HTTP-only `__Host-lp_session` cookie over HTTPS. |
| Google sign-in | Real | Supabase Auth with server-side PKCE S256 and JWT verification against JWKS via `keyfunc/v3`. Google sign-in availability follows the OAuth provider settings. |
| Balances and starter credits | Real accounting | PostgreSQL enforces non-negative balances and records changes in the ledger. With `STARTER_CREDITS=50`, each new account receives a one-time, idempotent grant of 50 demo credits for reviewer onboarding. |
| QRIS top-ups and webhook idempotency | Real sandbox integration | SumoPod Managed Payment Sandbox creates QRIS orders. Verified Svix webhooks credit completed payments once. Sandbox payments use demo funds. |
| Container pods | Real hardened containers | The public demo uses `remote-docker` via `cmd/runnerd` on an isolated local host when it is online. If the runner is offline, deployment fails safely and reserved credits are refunded. `local-docker` supports isolated development. With neither runner configured, pod behavior is simulated. |
| Security Advisor | Real policy check | Scores runtime and isolation settings from 0 to 100. |
| AI Gateway | Real accounting with live or mock upstream | The OpenAI-compatible API reserves credits and settles based on token usage, with per-key budgets and automatic refunds. The demo uses Google AI Studio's free tier and the descending Gemini 3.x fallback ladder. With upstream credentials unset, a deterministic Rp0 mock handles requests. |

## Quickstart

### 1. Run Go and PostgreSQL locally

```bash
docker run -d --name launchpad-pg --memory=512m \
  -e POSTGRES_USER=launchpad -e POSTGRES_PASSWORD=launchpad -e POSTGRES_DB=launchpad \
  -p 127.0.0.1:5433:5432 postgres:16-alpine

DATABASE_URL='postgres://launchpad:launchpad@127.0.0.1:5433/launchpad?sslmode=disable' \
  STARTER_CREDITS=50 ALLOW_SANDBOX_SIMULATOR=1 go run ./cmd/launchpad
```

Open `http://127.0.0.1:8080` and create an account. These settings use simulated pods and the local AI mock. Docker Compose also starts a local Go app and database with `docker compose up --build`.

In the public demo, `ALLOW_SANDBOX_SIMULATOR=1` enables **Uji auto-refund** and confirmation of legacy local-sandbox orders. New top-ups use SumoPod Managed Payment Sandbox. If SumoPod cannot create an order, Launchpad returns HTTP 502 without creating a local order.

For hardened pods, pull the pinned image into an isolated Docker daemon using the [runner setup](docs/DEPLOY_COOLIFY.md#isolated-remote-runner). Then choose one mode.

- **Local Docker** · Run the app against that daemon with `LAUNCHPAD_LOCAL_DOCKER=1`.
- **Remote Docker** · Run `go run ./cmd/runnerd` with the isolated daemon and a separate `REMOTE_RUNNER_SECRET` of at least 32 bytes. In another terminal, start the app with the same secret, `REMOTE_RUNNER_URL=http://127.0.0.1:8787`, and `LAUNCHPAD_LOCAL_DOCKER=0`. Use the HTTPS tunnel URL for Coolify.

### 2. Call the OpenAI-compatible gateway

In **AI & API Key**, select **Buat API key** and save the key when it appears. Pass it as a bearer token. For the public demo, use `https://launchpad.rahardjo.dev` and a model listed by `GET /v1/models`.

```bash
export LAUNCHPAD_API_KEY='sk-rlp-YOUR_KEY'
curl -fsS -i http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer ${LAUNCHPAD_API_KEY}" \
  -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"Halo dari Launchpad"}]}'

curl -fsS http://127.0.0.1:8080/v1/balance \
  -H "Authorization: Bearer ${LAUNCHPAD_API_KEY}"
```

The completion includes usage and credit headers. The balance endpoint reports your remaining credits and the key's spend.

## Threat Model & Key Controls

These controls describe the configuration after the hardening rollout.

- **Webhook replay and provider confusion.** Signature and timestamp checks precede processing. The transaction selects the order with an `AND p.provider` binding and a row lock. `UNIQUE(provider, provider_event_id)` and the atomic ledger write prevent duplicate credit.
- **Overspend and upstream failures.** A conditional Postgres update reserves credits before the AI call. The gateway restricts requests to the configured model allowlist, settles against token usage, and refunds reserves on upstream errors. Ledger metadata is sanitized before storage.
- **Cross-tenant access.** Pod, API key, and sandbox payment operations are scoped to the authenticated account.
- **Browser and proxy boundaries.** The app checks the configured host and mutation origins, uses secure session cookies over HTTPS, and enforces `script-src 'self'; style-src 'self'`. Rate limiting uses the caller address from Traefik and shares a bucket across each IPv6 `/64`. The production ingress must normalize forwarded client-IP headers before they reach the app.
- **Runner authentication and isolation.** `LPR1` authenticates requests with HMAC-SHA256, a timestamp, and a single-use nonce. The runner uses allowlisted templates from a pinned BusyBox image with `--pull=never`, `--network=none`, `--read-only`, `--user 65534:65534`, `--cap-drop=ALL`, `no-new-privileges`, and PID, memory, and CPU caps.

## Verification

The evidence log records the race-detector suite, 50 concurrent AI calls, 16 concurrent signed webhooks, the Linux static build, and Docker inspection of a hardened pod. The handoff summarizes the latest verified deployment. [Verification evidence](docs/VERIFICATION.md) · [Handoff](docs/HANDOFF.md)

## Go vs Rust SSE Streaming Proxy Benchmark (Measured)

Before introducing a second language stack for `/v1/chat/completions`, we benchmarked an isolated **Rust (`Axum` + `Tokio` + `reqwest`)** SSE streaming proxy head-to-head against an equivalent **Go (`net/http`)** proxy under identical conditions (`500` requests × `2` runs at `c=100` and `c=250`, ~300 ms / 3281-byte mock SSE stream, `cmp` byte-identical parity). See [bench/streaming-proxy/RESULTS.md](bench/streaming-proxy/RESULTS.md).

| Proxy | Concurrency | Error % | p95 ms (Run 1 / Run 2) | Peak RSS MiB (Run 1 / Run 2) |
| :--- | :--- | :--- | :--- | :--- |
| Go (`net/http`) | 100 | 0.00% | 340.4 / 326.4 | 24.7 / 26.6 |
| Rust (`Axum`) | 100 | 0.00% | 326.0 / 335.3 | 10.0 / 10.0 |
| Go (`net/http`) | 250 | 0.00% | 335.9 / 336.5 | 42.1 / 39.1 |
| Rust (`Axum`) | 250 | 0.00% | 352.8 / 334.6 | 19.4 / 20.2 |

**Verdict: keep Go only.** Latency and throughput were equal within run-to-run noise; Rust saved ~20 MiB peak RSS at 250 concurrent streams (`19–20 MiB` vs `39–42 MiB`), which is negligible relative to multi-second real LLM stream durations and does not justify dual-toolchain complexity.

---

## Day-2 Roadmap

1. Add Redis-backed per-key RPM and TPM limits alongside Postgres budget enforcement.
2. Add SSE support for `stream: true` and settle credits after the stream ends using usage data.
3. Move `cmd/runnerd` to a dedicated 24/7 sandbox VM with Cloudflare Access service tokens.
4. Revisit Rust if extreme single-node streaming concurrency makes memory the binding limit after Go tuning. The Go control plane and embedded vanilla console remain the project stack under `SMP-004`.

## License

[MIT](LICENSE)
