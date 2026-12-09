# Rahardjo Launchpad

Mini cloud platform & OpenAI-compatible AI gateway built in **Go + PostgreSQL**, designed as a focused vertical slice for SumoPod engineering selection and production-safe portfolio demonstration.

- **Live demo (Option B stateless web + isolated Postgres):** `https://launchpad.rahardjo.dev`

Core end-to-end flow:
**Register / Login + API Key → Signed Idempotent Top-up Webhook → Hardened Pods Deploy (+ Security Advisor) → Atomic Credit-Metered AI Gateway (`/v1/chat/completions`)**

---

## Architecture

```mermaid
flowchart LR
    Browser["Web UI / curl Client"] -->|"Session Cookie or Bearer sk-rlp-..."| WebApp["Go Control Plane (Launchpad HTTP)"]
    WebApp -->|"SQL Transactions (FOR UPDATE + UNIQUE event_id)"| PG[("PostgreSQL 16")]
    Sandbox["SumoPod Managed Payment Sandbox / Signed Simulator"] -->|"HTTPS POST + HMAC / Svix Signature"| WebApp
    WebApp -->|"APP_ENV=production -> Simulated Mode (No Docker Socket)"| SimPods["Safe Simulated Pods"]
    WebApp -->|"Local Demo Only (LAUNCHPAD_LOCAL_DOCKER=1)"| Docker["Isolated Local Docker (Colima / BusyBox 1.37)"]
    WebApp -->|"Atomic Reserve -> Upstream -> Settle / Refund"| AI["AI Upstream (Rp0 Mock or OpenAI-Compatible)"]
```

### Why Control Plane & Container Execution Are Separated
- **Fail-closed production guard:** `config.Validate()` refuses to start if `APP_ENV=production` and `LAUNCHPAD_LOCAL_DOCKER=1` are set together.
- **Public web deployment (`https://launchpad.rahardjo.dev`):** runs **only** the stateless Go binary (`~256 MiB` limit) and isolated PostgreSQL (`~512 MiB` limit) with **no** `/var/run/docker.sock` mounted on the host.
- **Local hardened runner (`LAUNCHPAD_LOCAL_DOCKER=1`):** executes allowlisted `busybox:1.37` templates (`heartbeat-worker`, `sleep-sandbox`) with `--pull=never`, `--network=none`, `--read-only`, `--user 65534:65534`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit=16`, `--memory=32m`, and `--cpus=0.10`.

---

## Honest Matrix: Real vs Sandbox / Simulated

| Capability | Status | Implementation Detail |
| :--- | :--- | :--- |
| Accounts, Sessions, Password Hashing | **Real** | PostgreSQL `users` & `sessions`, `bcrypt`, `HttpOnly` + `__Host-` cookie when HTTPS |
| Credit Balance & Audit Trail | **Real** | PostgreSQL `balance >= 0` check constraint + append-only `ledger_entries` |
| Payment Idempotency & Webhook Security | **Real** | Constant-time HMAC / Svix `v1` signature check (`±5m` skew) + `UNIQUE(provider, provider_event_id)` inside DB tx |
| SumoPod Managed Payment Sandbox | **Adapter Ready** | Calls `POST /api/v1/payments` with `X-Api-Key` when `SUMOPOD_PAY_API_KEY` is set; falls back to signed local webhook simulator otherwise |
| Container Pods Execution | **Real Locally / Safe Simulated in Prod** | Real hardened Docker containers locally (`LAUNCHPAD_LOCAL_DOCKER=1`); safe simulation on shared public VPS |
| Security Advisor | **Real Policy Check** | Computes `0–100` posture score from runtime flags & isolation boundary |
| AI Gateway (`/v1/chat/completions`) | **Real Accounting / Rp0 Mock Upstream** | OpenAI-compatible HTTP API with `Bearer sk-rlp-...`, per-key budget caps, atomic reserve/settle/refund; defaults to deterministic Rp0 mock unless `AI_UPSTREAM_URL` + `AI_UPSTREAM_KEY` are configured |

---

## Quickstart

### 1. Local Go + PostgreSQL (with optional real Docker Pods)
Start PostgreSQL 16 (example via Docker):
```bash
docker run -d --name launchpad-pg --memory=512m \
  -e POSTGRES_USER=launchpad -e POSTGRES_PASSWORD=launchpad -e POSTGRES_DB=launchpad \
  -p 127.0.0.1:5433:5432 postgres:16-alpine
```

Pull BusyBox (only if testing real local Docker Pods or `cmd/runnerd`):
```bash
docker pull busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
```

Run the server:
```bash
cp .env.example .env
DATABASE_URL="postgres://launchpad:launchpad@127.0.0.1:5433/launchpad?sslmode=disable" \
  ALLOW_SANDBOX_SIMULATOR=1 \
  LAUNCHPAD_LOCAL_DOCKER=1 \
  go run ./cmd/launchpad
```
Open `http://127.0.0.1:8080`.

### 2. Docker Compose (Safe Stateless Stack)
```bash
docker compose up --build
```

---

## Calling the OpenAI-Compatible Gateway

After registering an account in the UI, copy the once-shown `sk-rlp-...` key:

```bash
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer sk-rlp-YOUR_KEY" \
  -d '{
    "model": "gpt-4o-mini",
    "messages": [{"role": "user", "content": "Halo dari Launchpad"}]
  }'
```

Check remaining balance & per-key spend:
```bash
curl http://127.0.0.1:8080/v1/balance \
  -H "Authorization: Bearer sk-rlp-YOUR_KEY"
```

---

## Threat Model & Key Controls

- **Double-credit webhook replay / race:** Protected by `SELECT ... FOR UPDATE OF p` + `UNIQUE(provider, provider_event_id)` in the same Postgres transaction as the balance increment and ledger insert.
- **Concurrent AI overspend ("nombok" prevention):** Credits are reserved atomically upfront (`UPDATE users SET balance = balance - $1 WHERE id = $2 AND balance >= $1`) before calling the AI upstream; upstream errors trigger an automatic transactional refund (`ai_refund`).
- **Cross-tenant access (IDOR):** Every `/api/projects/{id}`, `/api/keys/{id}`, and `/api/sandbox/confirm` query scopes by authenticated `user_id` and returns `404` for cross-tenant IDs.
- **Host / CSRF abuse:** Production enforces `APP_ORIGIN` host allowlist (allowing loopback only on `GET /healthz`), `Origin` verification on browser mutations, `__Host-` `Secure` `HttpOnly` cookies over HTTPS, and per-IP rate limiting.
- **Container escape risk:** Allowlisted templates only, non-root `65534:65534`, read-only rootfs, `--network=none`, `--cap-drop=ALL`, strict PID/memory/CPU limits, and zero Docker socket access in production.

---

## Verification

See [docs/VERIFICATION.md](docs/VERIFICATION.md), [docs/HANDOFF.md](docs/HANDOFF.md), and [bench/streaming-proxy/RESULTS.md](bench/streaming-proxy/RESULTS.md) for the full test suite (`go test -race ./...`), concurrency stress tests (50 parallel AI calls, 16 parallel signed webhooks), `linux/amd64` static build, local `docker inspect` verification, and the isolated Go vs Rust SSE streaming proxy benchmark.

---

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

1. **Frontend migration:** React + Vite SPA consuming the same Go JSON API.
2. **Redis rate limiting:** Per-key `RPM` / `TPM` sliding-window limits alongside Postgres budget enforcement.
3. **SSE streaming settlement:** Streaming `POST /v1/chat/completions` (`stream=true`) with `stream_options.include_usage` post-stream settlement.
4. **Live LLM upstream:** Configurable OpenAI-compatible router upstream with per-model pricing.
5. **Rust data plane (evaluated & deferred):** Measured via [bench/streaming-proxy/RESULTS.md](bench/streaming-proxy/RESULTS.md) (keep Go-only unless single-node tens of thousands of streams make RSS the binding limit after tuning `GOMEMLIMIT`/`GOGC`).
