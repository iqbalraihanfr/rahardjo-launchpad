// Command mock-upstream emulates an OpenAI-compatible streaming endpoint:
// 20 SSE chunks 15ms apart (~300ms), a usage chunk, then "data: [DONE]".
package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

const (
	chunks   = 20
	interval = 15 * time.Millisecond
)

func main() {
	addr := envOr("ADDR", "127.0.0.1:18080")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", stream)
	log.Printf("mock-upstream listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func stream(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	for i := 0; i < chunks; i++ {
		time.Sleep(interval)
		if r.Context().Err() != nil {
			return
		}
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"model\":\"mock\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tok%02d \"},\"finish_reason\":null}]}\n\n", i)
		f.Flush()
	}
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"model\":\"mock\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n", chunks, chunks+12)
	f.Flush()
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	f.Flush()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
