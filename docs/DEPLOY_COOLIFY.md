# Deploying Rahardjo Launchpad (Option B) on Coolify

Target domain: `https://launchpad.rahardjo.dev`

This deployment intentionally runs **only** the stateless Go control plane (`256 MiB` RAM cap, `0.5` CPU) and an isolated PostgreSQL 16 instance (`512 MiB` RAM cap). **Do not** mount `/var/run/docker.sock` or set `LAUNCHPAD_LOCAL_DOCKER=1` (the application refuses to start if `APP_ENV=production` and `LAUNCHPAD_LOCAL_DOCKER=1` are combined).

---

## 1. Cloudflare DNS

1. Open Cloudflare DNS for `rahardjo.dev`.
2. Add an `A` record:
   - **Name:** `launchpad`
   - **IPv4 address:** `<VPS_PUBLIC_IP>`
   - **Proxy status:** Start with **DNS only (grey cloud)** so Traefik / Let's Encrypt HTTP-01 issues the TLS certificate cleanly (optional: switch to Proxied / Full strict afterward).

---

## 2. Coolify Resource Setup (`build: .`)

`docker-compose.coolify.yml` builds directly from the Go 1.26 multi-stage [Dockerfile](../Dockerfile) (producing an `11 MB` static binary with low build RAM/CPU footprint and no GHCR package auth dependency).

1. In Coolify, create a **New Resource → Docker Compose** connected to `https://github.com/iqbalraihanfr/rahardjo-launchpad` (`main` branch).
2. Set **Docker Compose Location** to `docker-compose.coolify.yml`.
3. Attach the service domain **`https://launchpad.rahardjo.dev`** to the `launchpad` service (`port 8080`).
4. Set required secrets in Coolify **Environment Variables** (never commit these to Git):
   - `POSTGRES_PASSWORD`: strong random password
   - `WEBHOOK_SECRET`: strong random 32+ char hex secret
   - `ALLOW_SANDBOX_SIMULATOR`: `1` (or `0` once live SumoPod Sandbox webhooks are connected)
5. Click **Deploy** and watch container healthchecks turn green.

*(Optional GitHub Actions CI + GHCR workflow template is stored at [ci-workflow.example.yml](ci-workflow.example.yml) if you later want to promote it to `.github/workflows/ci.yml` with `workflow` OAuth scope.)*

---

## 3. Connecting SumoPod Managed Payment Sandbox (Optional / Recommended)

1. Log in to your SumoPod Dashboard → **Managed Payment** → **Sandbox** → **Try Sandbox** (no KYC required).
2. Set the Sandbox webhook endpoint URL to:
   ```text
   https://launchpad.rahardjo.dev/api/webhooks/sumopod
   ```
3. Copy your Sandbox `X-Api-Key` and Svix webhook secret (`whsec_...`) into Coolify Environment Variables:
   - `SUMOPOD_PAY_API_KEY`
   - `SUMOPOD_PAY_WEBHOOK_SECRET`
4. Redeploy the `launchpad` service.

---

## 4. Post-Deploy Verification

```bash
curl -fsS https://launchpad.rahardjo.dev/healthz
# Expected: {"appEnv":"production","db":"ok","runtime":"simulated","status":"ok"}
```

Check in browser dev tools / curl:
- Visiting `https://launchpad.rahardjo.dev` sets `__Host-lp_session` with `Secure`, `HttpOnly`, and `SameSite=Lax`.
- Untrusted `Host` headers receive HTTP `403`.
- Pods page reports **Safe Sandbox (No Prod Docker Socket)** and `Security Advisor = 100 / 100`.
