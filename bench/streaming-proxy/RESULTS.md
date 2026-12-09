# Go vs Rust SSE streaming proxy: benchmark results

Date: 2026-12-09. Everything below was observed on one machine. No number is projected unless it is marked as derived.

## Setup

| Item | Value |
|---|---|
| Host | Apple M1, 8 cores, macOS 27.2.1, loopback only |
| Go | go1.27.4 darwin/arm64, `-trimpath -ldflags="-s -w"`, default GOGC, no GOMEMLIMIT |
| Rust | rustc 1.100.1 / cargo 1.100.1, `--release` with `strip = true`, default Tokio multi-thread runtime |
| Rust crates | axum 0.8.9, hyper 1.13.1, reqwest 0.12.28 (`stream`, no TLS), tokio 1.54.1, subtle 2 |
| Upstream mock | 20 SSE chunks 15 ms apart, then a usage chunk and `data: [DONE]`. About 300 ms per stream, 3281 bytes |
| Load | Go loadgen reads every stream to `[DONE]`. A request counts as OK only with HTTP 200, at least 1 non-empty chunk, and `[DONE]` |
| Runs | 500 requests at concurrency 100 and at concurrency 250. Each proxy is freshly started and warmed up (100 requests at c=20) before each run |
| RSS | `ps -o rss=` polled about every 100 ms during the run. Peak RSS is the highest sample. Idle RSS is taken after warm-up |

The benchmark ran locally on macOS with Go 1.27.4 and Rust/Cargo 1.100.1. The production [Dockerfile](../../Dockerfile) builds the Linux application with Go 1.26.

Parity check (`run.sh`): both proxies return 401 with no `Authorization` header and with a wrong bearer token. With the right token, both stream byte-identical output (3281 bytes, checked with `cmp`). The upstream timeout is 30 s on both sides. The request body limit is 1 MiB on both sides.

## Results

Run 1:

| proxy | conc | ok | p50 ms | p95 ms | p99 ms | TTFB p50 ms | TTFB p99 ms | req/s | err % | idle RSS MiB | peak RSS MiB |
|---|---|---|---|---|---|---|---|---|---|---|---|
| go-proxy | 100 | 500/500 | 323.7 | 340.4 | 341.1 | 18.73 | 37.36 | 305.8 | 0.00 | 15.3 | 24.7 |
| rust-proxy | 100 | 500/500 | 324.1 | 326.0 | 326.4 | 17.86 | 26.58 | 308.5 | 0.00 | 4.6 | 10.0 |
| go-proxy | 250 | 500/500 | 312.4 | 335.9 | 336.3 | 19.46 | 48.50 | 766.6 | 0.00 | 15.9 | 42.1 |
| rust-proxy | 250 | 500/500 | 325.2 | 352.8 | 356.4 | 20.72 | 48.95 | 727.1 | 0.00 | 4.8 | 19.4 |

Run 2 (same script, run straight after):

| proxy | conc | ok | p50 ms | p95 ms | p99 ms | TTFB p50 ms | TTFB p99 ms | req/s | err % | idle RSS MiB | peak RSS MiB |
|---|---|---|---|---|---|---|---|---|---|---|---|
| go-proxy | 100 | 500/500 | 323.2 | 326.4 | 327.0 | 18.47 | 24.08 | 308.9 | 0.00 | 15.8 | 26.6 |
| rust-proxy | 100 | 500/500 | 324.3 | 335.3 | 335.8 | 17.39 | 25.12 | 306.4 | 0.00 | 5.2 | 10.0 |
| go-proxy | 250 | 500/500 | 325.1 | 336.5 | 339.3 | 22.61 | 45.08 | 753.6 | 0.00 | 17.2 | 39.1 |
| rust-proxy | 250 | 500/500 | 319.6 | 334.6 | 338.4 | 19.63 | 41.56 | 758.1 | 0.00 | 4.8 | 20.2 |

TTFB is the time to the first `data:` chunk. It includes the mock's 15 ms sleep before the first chunk.

## Binaries and builds

| Artifact | Size (bytes) | Build time, cold |
|---|---|---|
| go-proxy-bin | 6,054,626 | 8.77 s (`go build` after `go clean -cache`, includes stdlib rebuild) |
| rust-proxy-bin | 2,147,632 | 26.01 s (`cargo build --release` after `cargo clean`, 101 dependency crates) |
| mock-upstream-bin | 5,544,898 | n/a |
| loadgen-bin | 5,647,074 | n/a |

The Rust `target/` directory is 162 MB after a release build. Tests: `go test ./...` passes (an auth test, a no-buffering streaming test, and a percentile test). `cargo test --release` passes (an auth-parity test). `cargo check` is clean.

## What the numbers say

- **Latency:** no consistent winner. The p50 values all fall between 312 and 326 ms. The p95/p99 lead changes sides between runs, so the gap is within run-to-run noise. Both proxies add a few ms over the 300 ms upstream stream.
- **Throughput:** bounded by the upstream (concurrency / ~0.32 s). It is equal within noise: 306–309 req/s at c=100 and 727–767 req/s at c=250.
- **Errors:** 0 % for both, in all 8 runs.
- **Memory:** this is the only clear difference. Rust idles at about 5 MiB against about 16 MiB for Go (about 3x less). At peak, Rust uses 10 MiB against 25–27 MiB at c=100, and 19–20 MiB against 39–42 MiB at c=250 (about 2–2.5x less). The absolute saving at 250 concurrent streams is about 20 MiB.
- Derived, not measured: (peak − idle) / 250 gives about 0.09–0.11 MiB per in-flight stream for Go and about 0.06 MiB for Rust.

## Verdict: keep Go only

The measured delta does not justify running a second language stack. Latency and throughput are the same within noise. The only real win is about 20 MiB of RSS at 250 concurrent streams, which is negligible on any VPS that already runs Postgres.

Real LLM upstreams are far slower than this mock. Time to first token is typically 0.3–2 s, and a full completion typically takes 5–60 s. A proxy overhead of a few ms is therefore well under 1 % of what users see. In return, a second stack would double the toolchains, CI, dependency and security review work, and on-call knowledge.

Revisit this only if one node must hold tens of thousands of concurrent streams and memory becomes the binding limit. Before that, try `GOMEMLIMIT` and GOGC tuning on the Go proxy, since this benchmark did not tune either.

## Caveats

- Loadgen, mock and proxy all share one 8-core laptop, so they compete for CPU. These results are from macOS loopback, not from Linux or a real network.
- N=500 per run is small. p99 is the 5th-worst sample, so it is noisy, as the swaps between the two runs show.
- RSS sampling every 100 ms can miss short spikes. Go RSS also depends on GC pacing, and neither GOGC nor GOMEMLIMIT was tuned.
- Neither proxy uses TLS. In production, TLS to the upstream would add the same cost to both.
- On this machine, the Xcode license had not been accepted, so the Rust build linked with the Command Line Tools: `DEVELOPER_DIR=/Library/Developer/CommandLineTools ./run.sh`. `run.sh` does not set this itself.

## Reproduce

```sh
cd bench/streaming-proxy
./run.sh                      # builds everything, checks parity, runs both concurrency levels
go test ./... && (cd rust-proxy && cargo test --release)
```

The script traps EXIT, INT and TERM and kills every server and RSS poller it started. `pgrep -fl -- -bin` was empty after both runs.
