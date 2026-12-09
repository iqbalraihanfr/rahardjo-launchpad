// Command go-proxy is a net/http SSE streaming proxy used as the Go side of
// the Go-vs-Rust benchmark. Behavior must stay identical to rust-proxy.
package main

import (
	"bytes"
	"crypto/subtle"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	upstreamTimeout = 30 * time.Second
	maxBodyBytes    = 1 << 20
)

func main() {
	addr := envOr("ADDR", "127.0.0.1:18081")
	upstream := envOr("UPSTREAM_URL", "http://127.0.0.1:18080")
	token := envOr("PROXY_TOKEN", "benchmark-token")
	client := &http.Client{
		Timeout: upstreamTimeout,
		// Default MaxIdleConnsPerHost (2) would churn connections under load;
		// reqwest keeps an unbounded idle pool, so match it for fairness.
		Transport: &http.Transport{MaxIdleConns: 0, MaxIdleConnsPerHost: 1024, IdleConnTimeout: 90 * time.Second},
	}
	log.Printf("go-proxy listening on %s -> %s", addr, upstream)
	log.Fatal(http.ListenAndServe(addr, newProxy(upstream, token, client)))
}

func newProxy(upstream, token string, client *http.Client) http.Handler {
	target := strings.TrimRight(upstream, "/") + "/v1/chat/completions"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "bad upstream request", http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "upstream error", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(resp.StatusCode)
		f, _ := w.(http.Flusher)
		buf := make([]byte, 32*1024)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return // client went away; context cancel stops upstream
				}
				if f != nil {
					f.Flush() // flush every read: never buffer SSE chunks
				}
			}
			if rerr != nil {
				return
			}
		}
	})
	return mux
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
