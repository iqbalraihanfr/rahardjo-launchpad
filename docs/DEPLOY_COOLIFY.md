# Deploying Rahardjo Launchpad (Option B) on Coolify

The public deployment at `https://launchpad.rahardjo.dev` runs a stateless Go control plane (256 MiB RAM, 0.5 CPU) and isolated PostgreSQL 16 (512 MiB RAM). Run Docker pods on a separate isolated host via `cmd/runnerd`. Keep `/var/run/docker.sock` out of the Coolify app and keep `LAUNCHPAD_LOCAL_DOCKER=0`. The control plane refuses to start with local Docker enabled in production.

## 1. Cloudflare DNS

In Cloudflare DNS, add a **DNS only** `A` record for `launchpad` pointing to your VPS public IP. Traefik handles Let's Encrypt HTTP-01 and supplies the client IP used for rate limiting.

## 2. Coolify resource and environment

1. Create a **Docker Compose** resource from [the GitHub repository](https://github.com/iqbalraihanfr/rahardjo-launchpad) on `main`.
2. Set **Docker Compose Location** to `docker-compose.coolify.yml`. It builds the static Go binary using the [Go 1.26 Dockerfile](../Dockerfile).
3. Attach `https://launchpad.rahardjo.dev` to the `launchpad` service on port `8080`.
4. Set the following values in Coolify **Environment Variables**. Store secrets in Coolify or on the isolated runner host as appropriate.
5. Deploy and wait for both services to become healthy.

| Variable | Production value |
| --- | --- |
| `POSTGRES_PASSWORD` | Required. Generate a strong random URL-safe password, such as hex from `openssl rand -hex 32`. Compose interpolates it into the database URL. |
| `POSTGRES_USER`, `POSTGRES_DB` | Both default to `launchpad`. |
| `DATABASE_URL` | Composed automatically from the PostgreSQL settings and the internal `postgres:5432` service. |
| `PORT`, `APP_ENV`, `LAUNCHPAD_LOCAL_DOCKER` | Fixed by Compose to `8080`, `production`, and `0`. |
| `APP_ORIGIN` | Public HTTPS origin. Defaults to `https://launchpad.rahardjo.dev`. |
| `WEBHOOK_SECRET` | Required. Use a distinct random secret at least 32 characters long. |
| `STARTER_CREDITS` | Set to `50` on the release that forwards this variable to the app to grant 50 demo credits once per new account. |
| `ALLOW_SANDBOX_SIMULATOR` | Set to `1` to enable **Uji auto-refund** (a simulated AI upstream failure) and confirmation of legacy local-sandbox orders. New top-ups use the configured SumoPod Sandbox. If SumoPod cannot create an order, Launchpad returns HTTP 502 without creating a local order. |
| `SUMOPOD_PAY_BASE_URL` | Defaults to `https://api-pay-sandbox.sumopod.com/api/v1`. |
| `SUMOPOD_PAY_API_KEY` | SumoPod Managed Payment Sandbox `X-Api-Key`. |
| `SUMOPOD_PAY_WEBHOOK_SECRET` | Svix signing secret from the Sandbox webhook endpoint. |
| `SUMOPOD_MIN_TOPUP` | Sandbox minimum, `1000` by default. |
| `REMOTE_RUNNER_URL` | HTTPS tunnel origin on a separate hostname, such as `https://runner.<domain>`, without a path, query, or fragment. |
| `REMOTE_RUNNER_SECRET` | At least 32 bytes. Use the same value in Coolify and on `runnerd`, and a different value for `WEBHOOK_SECRET`. |
| `REMOTE_RUNNER_CF_ACCESS_ID`, `REMOTE_RUNNER_CF_ACCESS_SECRET` | Set both when the tunnel is protected by Cloudflare Access using a service token. Otherwise leave both empty. |
| `SUPABASE_URL`, `SUPABASE_ANON_KEY` | Project HTTPS URL and public anon key from the dedicated Supabase project. |
| `AI_UPSTREAM_URL` | OpenAI-compatible base URL. For Google AI Studio, use `https://generativelanguage.googleapis.com/v1beta/openai`. |
| `AI_UPSTREAM_KEY` | Google AI Studio free-tier API key. |
| `AI_UPSTREAM_MODEL` | `gemini-4-hydrogen` for the demo. |
| `AI_UPSTREAM_FALLBACK_MODELS` | Set the demo's comma-separated order to `gemini-3.8-flash,gemini-3.7-flash,gemini-3.6-flash,gemini-3.5-flash,gemini-3.5-flash-lite`. |
| `AI_REASONING_EFFORT` | Use `low`. The app defaults to `low` for Google AI Studio. |
| `POD_DEPLOY_COST`, `AI_REQUEST_COST` | Default to `10` credits per Pod deployment and `8` credits reserved per AI request before settlement. |

## 3. Integrations

### SumoPod Managed Payment Sandbox

1. In SumoPod, open **Managed Payment → Sandbox → Try Sandbox**.
2. Set the Sandbox webhook endpoint to `https://launchpad.rahardjo.dev/api/webhooks/sumopod`.
3. Configure `SUMOPOD_PAY_API_KEY` and `SUMOPOD_PAY_WEBHOOK_SECRET` in Coolify, then redeploy. Use Sandbox test payments to verify webhook delivery.

### Supabase Google sign-in

Enable the Google provider in the dedicated Supabase project. Configure Google's OAuth client to accept the Supabase callback shown in the provider settings. Add `https://launchpad.rahardjo.dev/api/auth/google/callback` to the Supabase redirect allowlist. If the Google consent screen is in **Testing**, add authorized reviewer accounts to its test-user list.

### Isolated remote runner

On the separate runner host, start a dedicated Colima profile and pull the pinned image into its Docker daemon. The example digest was verified on `linux/arm64`.

```bash
colima start --profile launchpad --cpu 1 --memory 1 --disk 10
unset DOCKER_CONTEXT
export DOCKER_HOST="unix://${HOME}/.colima/launchpad/docker.sock"
docker pull busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec
go build -o /tmp/launchpad-runnerd ./cmd/runnerd
# Load REMOTE_RUNNER_SECRET from the runner host's secret store before starting.
RUNNERD_LISTEN=127.0.0.1:8787 /tmp/launchpad-runnerd
```

In Cloudflare, create a named Tunnel and run its `cloudflared` connector on the runner host. Add a public hostname such as `runner.<domain>` pointing to `http://127.0.0.1:8787`. Set its HTTPS origin and the same runner secret in Coolify. If you enable Cloudflare Access, allow the service token on the runner hostname and set both Access credentials in Coolify.

Keep Colima, `runnerd`, and `cloudflared` running during the demo. The Coolify stack can remain up during runner outages. Pod deployments fail safely and refund credits while the runner is unavailable.

## 4. Post-deploy verification

```bash
curl -fsS https://launchpad.rahardjo.dev/healthz
```

With all demo integrations configured, expect this response after the starter-credit rollout.

```json
{"aiModel":"gemini-4-hydrogen","appEnv":"production","db":"ok","googleAuth":true,"liveAIUpstream":true,"runtime":"remote-docker","starterCredits":50,"status":"ok","sumoPodSandbox":true}
```

- After signing in, check that `__Host-lp_session` includes `Secure`, `HttpOnly`, and `SameSite=Lax`. Check that a new account shows 50 credits after registration.
- Open the Pods page, deploy a **Heartbeat Worker**, check its logs, and stop it. The health response indicates the configured runtime, while this smoke test confirms the runner is reachable.
- Send a short prompt from **AI & API Key** and check that the response shows the model and settled credit charge.
