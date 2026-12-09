#!/usr/bin/env bash
# Go vs Rust SSE streaming proxy benchmark. Run from anywhere:
#   ./run.sh
# Env overrides: N (requests per run, default 500), CONCURRENCY ("100 250"),
# MOCK_PORT / GO_PORT / RUST_PORT (18080 / 18081 / 18082).
set -eo pipefail
cd "$(dirname "$0")"
export PATH="$HOME/.cargo/bin:$PATH"

N="${N:-500}"
CONCURRENCY="${CONCURRENCY:-100 250}"
MOCK_PORT="${MOCK_PORT:-18080}"
GO_PORT="${GO_PORT:-18081}"
RUST_PORT="${RUST_PORT:-18082}"
TOKEN="benchmark-token"
LOGS=logs
mkdir -p "$LOGS"

PIDS=()
cleanup() {
  for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null || true; done
  for p in "${PIDS[@]}"; do wait "$p" 2>/dev/null || true; done
}
trap cleanup EXIT INT TERM

# 250 client conns + 250 inbound + 250 upstream conns exceed macOS' default 256 fds.
ulimit -n 10240 2>/dev/null || ulimit -n 4096 || true

echo "== build"
go build -trimpath -ldflags="-s -w" -o mock-upstream-bin ./mock-upstream
go build -trimpath -ldflags="-s -w" -o go-proxy-bin ./go-proxy
go build -trimpath -ldflags="-s -w" -o loadgen-bin ./loadgen
(cd rust-proxy && cargo build --release --quiet)
cp rust-proxy/target/release/rust-proxy rust-proxy-bin

wait_port() { # wait up to 5s for a listener
  for _ in $(seq 1 50); do
    curl -s -o /dev/null "http://127.0.0.1:$1/" && return 0
    sleep 0.1
  done
  echo "port $1 never came up" >&2; return 1
}

ADDR="127.0.0.1:$MOCK_PORT" ./mock-upstream-bin 2>"$LOGS/mock.log" &
PIDS+=($!)
wait_port "$MOCK_PORT"
UPSTREAM="http://127.0.0.1:$MOCK_PORT"

start_proxy() { # name port -> sets PROXY_PID
  ADDR="127.0.0.1:$2" UPSTREAM_URL="$UPSTREAM" PROXY_TOKEN="$TOKEN" "./$1-bin" 2>>"$LOGS/$1.log" &
  PROXY_PID=$!
  PIDS+=("$PROXY_PID")
  wait_port "$2"
}
stop_proxy() { kill "$1" 2>/dev/null || true; wait "$1" 2>/dev/null || true; }
rss_kib() { ps -o rss= -p "$1" | tr -d ' '; }

echo "== parity check"
start_proxy go-proxy "$GO_PORT"; GO_PID=$PROXY_PID
start_proxy rust-proxy "$RUST_PORT"; RUST_PID=$PROXY_PID
for port in "$GO_PORT" "$RUST_PORT"; do
  url="http://127.0.0.1:$port/v1/chat/completions"
  printf '%s noauth=%s badauth=%s ' "$port" \
    "$(curl -s -o /dev/null -w '%{http_code}' -X POST "$url" -d '{}')" \
    "$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Authorization: Bearer nope' "$url" -d '{}')"
  curl -sN -X POST -H "Authorization: Bearer $TOKEN" "$url" -d '{}' >"$LOGS/stream-$port.txt"
  echo "stream_bytes=$(wc -c <"$LOGS/stream-$port.txt" | tr -d ' ')"
done
cmp -s "$LOGS/stream-$GO_PORT.txt" "$LOGS/stream-$RUST_PORT.txt" \
  && echo "streams byte-identical: yes" || { echo "streams differ" >&2; exit 1; }
stop_proxy "$GO_PID"; stop_proxy "$RUST_PID"

echo "== benchmark (N=$N, each run on a freshly started proxy after warm-up)"
ROWS=""
for c in $CONCURRENCY; do
  for name in go-proxy rust-proxy; do
    port=$GO_PORT; [ "$name" = rust-proxy ] && port=$RUST_PORT
    url="http://127.0.0.1:$port/v1/chat/completions"
    start_proxy "$name" "$port"; pid=$PROXY_PID
    ./loadgen-bin -url "$url" -c 20 -n 100 -token "$TOKEN" >/dev/null # warm-up
    idle=$(rss_kib "$pid")

    rssfile="$LOGS/$name-c$c.rss"; echo 0 >"$rssfile"
    ( max=0
      while kill -0 "$pid" 2>/dev/null; do
        r=$(rss_kib "$pid" 2>/dev/null || echo 0)
        if [ -n "$r" ] && [ "$r" -gt "$max" ]; then max=$r; echo "$max" >"$rssfile"; fi
        sleep 0.1
      done ) &
    poller=$!; PIDS+=("$poller")

    out=$(./loadgen-bin -url "$url" -c "$c" -n "$N" -token "$TOKEN" 2>>"$LOGS/loadgen.log")
    kill "$poller" 2>/dev/null || true; wait "$poller" 2>/dev/null || true
    peak=$(cat "$rssfile")
    stop_proxy "$pid"

    IFS=$'\t' read -r ok errs p50 p95 p99 t50 t99 rps errpct <<<"$out"
    row=$(printf '| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %.1f | %.1f |' \
      "$name" "$c" "$ok/$N" "$p50" "$p95" "$p99" "$t50" "$t99" "$rps" "$errpct" \
      "$(echo "$idle/1024" | bc -l)" "$(echo "$peak/1024" | bc -l)")
    echo "$row"
    ROWS="$ROWS$row"$'\n'
    sleep 1 # let sockets drain between runs
  done
done

echo
echo "| proxy | conc | ok | p50 ms | p95 ms | p99 ms | TTFB p50 ms | TTFB p99 ms | req/s | err % | idle RSS MiB | peak RSS MiB |"
echo "|---|---|---|---|---|---|---|---|---|---|---|---|"
printf '%s' "$ROWS"
echo
echo "binary sizes (bytes):"
for b in go-proxy-bin rust-proxy-bin mock-upstream-bin loadgen-bin; do
  printf '  %-18s %s\n' "$b" "$(wc -c <"$b" | tr -d ' ')"
done
